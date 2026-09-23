//go:build !notikv
// +build !notikv

package meta

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juju/ratelimit"
	"github.com/pingcap/kvproto/pkg/kvrpcpb"
	"github.com/pingcap/kvproto/pkg/pdpb"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/tikv/client-go/v2/config"
	"github.com/tikv/client-go/v2/tikv"
	"github.com/tikv/client-go/v2/tikvrpc"
	"github.com/tikv/client-go/v2/util"
	pd "github.com/tikv/pd/client"
	pderr "github.com/tikv/pd/client/errs"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
)

var myHost []byte

func init() {
	// 20260530: default 1s storms PD leader with Health/Check from 10-thousands of pd-clients.
	// The result is only consumed when enableForwarding=true (which is false by default);
	// So we disable it by setting a very long interval
	pd.LeaderHealthCheckInterval = 10 * time.Minute

	if h, err := os.Hostname(); err != nil || h == "" {
		panic(fmt.Sprintf("get hostname: %s, host: %q", err, h))
	} else {
		myHost = []byte(h)
	}
}

// Keep JuiceFS-specific TiKV client workarounds here instead of forking
// client-go: PD probe suppression and StoreSafeTS throttling.
func newTikvKVStore(pdAddrs []string) (*tikv.KVStore, error) {
	pdClient, err := newPDClient(pdAddrs)
	if err != nil {
		return nil, err
	}
	pdClient = util.InterceptedPDClient{Client: pdClient}

	codecClient := tikv.NewCodecPDClient(tikv.ModeTxn, pdClient)
	pdClient = codecClient

	cfg := config.GetGlobalConfig()
	uuid := fmt.Sprintf("tikv-%v", pdClient.GetClusterID(context.TODO()))
	tlsConfig, err := cfg.Security.ToTLSConfig()
	if err != nil {
		return nil, err
	}
	spkv, err := tikv.NewEtcdSafePointKV(pdAddrs, tlsConfig)
	if err != nil {
		return nil, err
	}

	rpcClient := tikv.NewRPCClient(tikv.WithSecurity(cfg.Security), tikv.WithCodec(codecClient.GetCodec()))
	store, err := tikv.NewKVStore(uuid, pdClient, spkv, newThrottledSafeTSClient(rpcClient))
	if err != nil {
		return nil, err
	}
	if cfg.TxnLocalLatches.Enabled {
		store.EnableTxnLocalLatches(cfg.TxnLocalLatches.Capacity)
	}
	triggerPing(pdClient, true)
	return store, nil
}

// 20260706: client-go polls StoreSafeTS every 2s. With many JuiceFS mounts, those RPCs
// pile up on TiKV's shared `check-leader` worker, causing lots of `TiKV_pending_task` alerts;
// throttle them per store while returning a conservative safeTS.
// CAUTIOUS: reconsider here when we enable StaleRead in the future
type cachedSafeTS struct {
	safeTS    uint64
	updatedAt time.Time
}

type storeSafeTSClient struct {
	tikv.Client

	mu    sync.Mutex
	cache map[string]cachedSafeTS
}

func newThrottledSafeTSClient(client tikv.Client) tikv.Client {
	return &storeSafeTSClient{
		Client: client,
		cache:  make(map[string]cachedSafeTS),
	}
}

func (c *storeSafeTSClient) SendRequest(ctx context.Context, addr string, req *tikvrpc.Request, timeout time.Duration) (*tikvrpc.Response, error) {
	if req.Type != tikvrpc.CmdStoreSafeTS {
		return c.Client.SendRequest(ctx, addr, req, timeout)
	}
	if r := req.StoreSafeTS().GetKeyRange(); r != nil && (len(r.GetStartKey()) != 0 || len(r.GetEndKey()) != 0) {
		return c.Client.SendRequest(ctx, addr, req, timeout)
	}

	const storeSafeTSUpdateInterval = 3 * time.Minute
	now := time.Now()
	c.mu.Lock()
	entry, ok := c.cache[addr]
	if ok && now.Sub(entry.updatedAt) < storeSafeTSUpdateInterval {
		c.mu.Unlock()
		return &tikvrpc.Response{Resp: &kvrpcpb.StoreSafeTSResponse{SafeTs: entry.safeTS}}, nil
	}
	c.mu.Unlock()

	resp, err := c.Client.SendRequest(ctx, addr, req, timeout)
	if err != nil {
		return nil, err
	}
	safeTS := resp.Resp.(*kvrpcpb.StoreSafeTSResponse).GetSafeTs()

	c.mu.Lock()
	c.cache[addr] = cachedSafeTS{safeTS: safeTS, updatedAt: time.Now()}
	c.mu.Unlock()
	return resp, nil
}

func pdLogOptions() zap.Option {
	return zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return &pdLogFilter{Core: core}
	})
}

type pdLogFilter struct {
	zapcore.Core
}

func (f *pdLogFilter) With(fields []zapcore.Field) zapcore.Core {
	return &pdLogFilter{Core: f.Core.With(fields)}
}

func (f *pdLogFilter) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if f.Enabled(ent.Level) {
		return ce.AddCore(ent, f)
	}
	return ce
}

func (f *pdLogFilter) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	if ent.Level == zapcore.ErrorLevel && (ent.Message == "[tso] getTS error" || ent.Message == "updateTS error") {
		for _, field := range fields {
			if field.Key == "error" && field.Type == zapcore.ErrorType {
				if err, ok := field.Interface.(error); ok && errors.Is(err, pderr.ErrClientTSOStreamClosed) { // 20261113: too many warnings after upgrading tikv to v8.5.6
					return nil
				}
			}
		}
	}
	if ent.Level == zapcore.WarnLevel &&
		ent.Message == "get timestamp too slow" {
		for _, field := range fields {
			if field.Type == zapcore.DurationType && field.Key == "cost time" {
				if time.Duration(field.Integer) < 300*time.Millisecond { // 20260604: ignore massive warnings like `[2026/06/04 12:45:56.592 +08:00] [WARN] [pd.go:152] ["get timestamp too slow"] [component=tikv] [pid=3073026] ["cost time"=31.689363ms]`
					return nil
				}
				break
			}
		}
	}
	return f.Core.Write(ent, fields)
}

// Same as tikv.NewPDClient, except it short-circuits PD service mode probing to
// avoid one extra background GetClusterInfo loop per mount.
func newPDClient(pdAddrs []string) (pd.Client, error) {
	cfg := config.GetGlobalConfig()
	// Those will be used here and in etcd client
	cfg.TiKVClient.GrpcKeepAliveTime = 60
	cfg.TiKVClient.GrpcKeepAliveTimeout = 20
	pdClient, err := pd.NewClient(
		pdAddrs,
		pd.SecurityOption{
			CAPath:   cfg.Security.ClusterSSLCA,
			CertPath: cfg.Security.ClusterSSLCert,
			KeyPath:  cfg.Security.ClusterSSLKey,
		},
		pd.WithGRPCDialOptions(
			grpc.WithKeepaliveParams(keepalive.ClientParameters{
				Time:    time.Duration(cfg.TiKVClient.GrpcKeepAliveTime) * time.Second,
				Timeout: time.Duration(cfg.TiKVClient.GrpcKeepAliveTimeout) * time.Second,
			}),
			grpc.WithUnaryInterceptor(staticPDServiceModeInterceptor), // 20260602: eliminate unnecessary PD service mode probe every 3s
		),
		pd.WithCustomTimeoutOption(time.Duration(cfg.PDClient.PDServerTimeout)*time.Second),
		pd.WithForwardingOption(config.GetGlobalConfig().EnableForwarding),
	)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return pdClient, nil
}

func staticPDServiceModeInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	const pdGetClusterInfoFullMethod = "/pdpb.PD/GetClusterInfo"
	if method != pdGetClusterInfoFullMethod {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	resp, ok := reply.(*pdpb.GetClusterInfoResponse)
	if !ok {
		return invoker(ctx, method, req, reply, cc, opts...)
	}

	// This deployment runs in classic PD mode; avoid the PD client's 3s mode probe.
	*resp = pdpb.GetClusterInfoResponse{
		Header:       &pdpb.ResponseHeader{},
		ServiceModes: []pdpb.ServiceMode{pdpb.ServiceMode_PD_SVC_MODE},
	}
	return nil
}

func triggerPing(pdClient pd.Client, enable bool) {
	members, err := pdClient.GetAllMembers(context.Background())
	if err != nil {
		logger.Warnf("TiKV get members: %s", err)
	}
	pdServers := make([]string, 0, len(members))
	for _, m := range members {
		for _, h := range m.GetClientUrls() {
			pdServers = append(pdServers, strings.TrimPrefix(h, "http://"))
		}
	}
	stores, err := pdClient.GetAllStores(context.Background())
	if err != nil {
		logger.Warnf("TiKV get stores: %s", err)
	}
	kvServers := make([]string, 0, len(stores))
	for _, store := range stores {
		kvServers = append(kvServers, store.GetAddress())
	}
	if enable {
		utils.BatchStartPing(append(pdServers, kvServers...), "tikv")
	} else {
		utils.BatchStopPing(append(pdServers, kvServers...))
	}
}

const (
	fillAttrThrottleQPS = 200000 // Limit fillAttr to at most 200k entries per second to avoid overloading tikv, this number is chosen as it won't throttle a single-threaded readdirplus
	lookupThrottleQPS   = 100000 // Lookup has many invalid queries returning ENOENT; limit them to avoid saturating CPU.
	getattrThrottleQPS  = 40000  // Block crude agents
	scanThrottleQPS     = 400000 // Dentry scans are also used by `calcDirStat` caused by trash cleanup.
)

var (
	fillAttrRateLimit = ratelimit.NewBucketWithQuantum(time.Second, fillAttrThrottleQPS, fillAttrThrottleQPS)
	fillAttrThrottle  = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "fillattr_throttle",
		Help: "Number of times fillAttr was throttled in TiKV.",
	})

	getattrRateLimit = ratelimit.NewBucketWithQuantum(time.Second, getattrThrottleQPS, getattrThrottleQPS)
	getattrThrottle  = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "getattr_throttle",
		Help: "Number of times getattr was throttled in TiKV.",
	})

	scanRateLimit = ratelimit.NewBucketWithQuantum(time.Second, scanThrottleQPS, scanThrottleQPS)
	scanThrottle  = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "scan_throttle",
		Help: "Number of times scan is throttled in TiKV.",
	})

	lookupRateLimit = ratelimit.NewBucketWithQuantum(time.Second, lookupThrottleQPS, lookupThrottleQPS)
	lookupThrottle  = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "lookup_throttle",
		Help: "Number of times lookup was throttled in TiKV.",
	})
)

func init() {
	if v, ok := os.LookupEnv("JFS_FILL_ATTR_QPS"); ok && v != "" {
		if qps, err := strconv.ParseInt(v, 10, 64); err != nil || qps <= 0 {
			logger.Warnf("Invalid JFS_FILL_ATTR_QPS %q: %v", v, err)
		} else {
			fillAttrRateLimit = ratelimit.NewBucketWithQuantum(time.Second, qps, qps)
			logger.Infof("Update JFS_FILL_ATTR_QPS to %d", qps)
		}
	}
	if v, ok := os.LookupEnv("JFS_GETATTR_QPS"); ok && v != "" {
		if qps, err := strconv.ParseInt(v, 10, 64); err != nil || qps <= 0 {
			logger.Warnf("Invalid JFS_GETATTR_QPS %q: %v", v, err)
		} else {
			getattrRateLimit = ratelimit.NewBucketWithQuantum(time.Second, qps, qps)
			logger.Infof("Update JFS_GETATTR_QPS to %d", qps)
		}
	}
	if v, ok := os.LookupEnv("JFS_SCAN_QPS"); ok && v != "" {
		if qps, err := strconv.ParseInt(v, 10, 64); err != nil || qps <= 0 {
			logger.Warnf("Invalid JFS_SCAN_QPS %q: %v", v, err)
		} else {
			scanRateLimit = ratelimit.NewBucketWithQuantum(time.Second, qps, qps)
			logger.Infof("Update JFS_SCAN_QPS to %d", qps)
		}
	}
	if v, ok := os.LookupEnv("JFS_LOOKUP_QPS"); ok && v != "" {
		if qps, err := strconv.ParseInt(v, 10, 64); err != nil || qps <= 0 {
			logger.Warnf("Invalid JFS_LOOKUP_QPS %q: %v", v, err)
		} else {
			lookupRateLimit = ratelimit.NewBucketWithQuantum(time.Second, qps, qps)
			logger.Infof("Update JFS_LOOKUP_QPS to %d", qps)
		}
	}
}

func throttleFillAttr(entries []*Entry) {
	if d := fillAttrRateLimit.Take(int64(len(entries))); d > 0 {
		fillAttrThrottle.Inc()
		logger.Infof("FillAttr throttled %s after handling %d items, first inode %d", d, len(entries), entries[0].Inode)
		time.Sleep(d)
	}
}

func throttleGetAttr(inode Ino) {
	if d := getattrRateLimit.Take(1); d > 0 {
		getattrThrottle.Inc()
		logger.Infof("GetAttr throttled %s before querying %d", d, inode)
		time.Sleep(d)
	}
}

func throttleLookup(parent Ino, name string) {
	if d := lookupRateLimit.Take(1); d > 0 {
		lookupThrottle.Inc()
		logger.Infof("Lookup throttled %s before querying %d/%s", d, parent, name)
		time.Sleep(d)
	}
}

func throttleScan(begin, end []byte, handled int64, elapsed time.Duration) {
	if !isDentryScan(begin, end) {
		return
	}
	if d := scanRateLimit.Take(handled); d > 0 {
		scanThrottle.Inc()
		logger.Infof("Scan throttled %s after handling %d items in %s, begin: %q, end: %q", d, handled, elapsed, begin, end)
		time.Sleep(d)
	}
}

func registerThrottleMetrics(reg prometheus.Registerer) {
	reg.MustRegister(fillAttrThrottle, getattrThrottle, lookupThrottle, scanThrottle)
}

func isDentryScan(begin, end []byte) bool {
	const entryKeyLen = 1 + 8 + 1 // A + inode + D/E
	if len(end) < entryKeyLen || len(begin) < len(end) {
		return false
	}
	prefixLen := len(end) - entryKeyLen
	if begin[prefixLen] != 'A' || begin[prefixLen+9] != 'D' {
		return false
	}
	if end[prefixLen] != 'A' || end[prefixLen+9] != 'E' {
		return false
	}
	return bytes.Equal(begin[:prefixLen+9], end[:prefixLen+9])
}

// JuiceFS-specific xattrs used by inode lifecycle and deletion tracking.
const (
	CreatedFromXattrName     = "created_from"
	DeletedFromXattrName     = "deleted_from"
	DeletedByXattrName       = "deleted_by"
	DeletedAtXattrName       = "deleted_at"
	DeletedMethodXattrName   = "deleted_method"
	DeleteContainerXattrName = "delete_container"
)

func (m *kvMeta) attachDeleteSource(ctx Context, tx *kvTxn, inode Ino, method string) bool {
	tx.set(m.xattrKey(inode, DeletedFromXattrName), myHost)
	proc := fmt.Sprintf("[pid:%d]", ctx.Pid())
	if procName := FullProcOf(ctx.Pid()); len(procName) > 0 {
		proc += " " + procName
	}
	tx.set(m.xattrKey(inode, DeletedByXattrName), []byte(proc))
	tx.set(m.xattrKey(inode, DeletedAtXattrName), []byte(time.Now().Format("2006-01-02 15:04:05.000")))
	tx.set(m.xattrKey(inode, DeletedMethodXattrName), []byte(method))
	if cid := ContainerIDOf(ctx.Pid()); len(cid) > 0 {
		tx.set(m.xattrKey(inode, DeleteContainerXattrName), []byte(cid))
	} else if ProcOf(ctx.Pid()) == "containerd" { // containerd **on host** can be mad to delete all files, we haven't figured out why, so just block all deletions from host containerd
		logger.Warnf("Containerd(%s) is deleting %d, will block", proc, inode)
		return true
	}
	return false
}

func (m *kvMeta) deleteKnownXattrs(tx *kvTxn, inode Ino) {
	// Keep fixed JuiceFS xattrs compatible with old clients that only remove delfile keys.
	// TODO: remove me when all clients finish upgrading
	tx.delete(m.xattrKey(inode, CreatedFromXattrName))
	tx.delete(m.xattrKey(inode, keyCacheProvider))
	tx.delete(m.xattrKey(inode, DeletedFromXattrName))
	tx.delete(m.xattrKey(inode, DeletedByXattrName))
	tx.delete(m.xattrKey(inode, DeletedAtXattrName))
	tx.delete(m.xattrKey(inode, DeletedMethodXattrName))
	tx.delete(m.xattrKey(inode, DeleteContainerXattrName))
}
