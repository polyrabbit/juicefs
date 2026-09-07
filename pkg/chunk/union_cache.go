package chunk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
)

// Questions:
// 1. Should small files be read from the shared cache without any checks, or should the index be consulted first?
// 2. Should the shared cache be accessed without consulting the index?
// 3. Should warmup support small files?

// Avoid writing too many small files to shared cache, also for performance reasons, need to ensure more data is written to shared cache first
const (
	gpfsCacheThreshold = 64<<10 + 1
	cacheWriteDisabled = math.MaxInt
)

var (
	errStageTooSmall    = errors.New("data too small to stage")
	errStageUnsupported = errors.New("cache does not support staging")
)

type CacheLayer struct {
	CacheManager
	writeback      bool
	cacheThreshold int
	replicas       int
	source         Source
	maxConcurrency int
	readers        *atomic.Int64
	loaders        *atomic.Int64 // to avoid `runtime: program exceeds 10000-thread limit`
}

func newCacheLayer(cm CacheManager, source Source, writeback bool, cacheThreshold, replicas, maxConcurrency int) CacheLayer {
	return CacheLayer{
		CacheManager:   cm,
		source:         source,
		writeback:      writeback,
		cacheThreshold: cacheThreshold,
		replicas:       replicas,
		maxConcurrency: maxConcurrency,
		readers:        &atomic.Int64{},
		loaders:        &atomic.Int64{},
	}
}

type UnionCache struct {
	shared []CacheLayer
	local  CacheLayer
	config *Config
}

func (u *UnionCache) cache(key string, p *Page, force, dropCache bool) {
	var wg sync.WaitGroup
	forceLocal := force
	for _, sc := range u.shared {
		if sc.cacheThreshold == cacheWriteDisabled {
			continue // p2p cache does not accept peer write for now, so we must propagate `force` to local cache
		}
		if force { // force=true: fillCache or prefetch, always fill shared cache explicitly
			forceLocal = false // When warming up, a best effort to write to local cache should be enough
			wg.Add(1)
			p.Acquire()
			go func() {
				sc.cache(key, p, true, dropCache)
				wg.Done()
				p.Release()
			}()
		} else if len(p.Data) >= sc.cacheThreshold {
			sc.cache(key, p, force, dropCache) // no IO involved
		}
	}
	u.local.cache(key, p, forceLocal, dropCache)
	wg.Wait()
}

func (u *UnionCache) cacheBelow(key string, p *Page, source Source) {
	for _, sc := range u.shared {
		if len(p.Data) >= sc.cacheThreshold && sc.source < source { // lower cache is cheaper
			sc.cache(key, p, false, false)
		}
	}
	if len(p.Data) >= u.local.cacheThreshold && u.local.source < source {
		u.local.cache(key, p, false, false)
	}
}

type fileToucher interface {
	touch(key string)
}

var _ fileToucher = (*remoteCacheClient)(nil)

func (u *UnionCache) touchAbove(key string, source Source) {
	for _, sc := range u.shared {
		if sc.source > source { // ensure they won't be evicted by expire
			if ft, ok := sc.CacheManager.(fileToucher); ok && sc.hasCapacity() {
				sc.loaders.Add(1)
				ft.touch(key)
				sc.loaders.Add(-1)
			}
		}
	}
}

func (u *UnionCache) remove(key string, staging bool) {
	var wg sync.WaitGroup
	for _, sc := range u.shared {
		wg.Add(1)
		go func(sc CacheManager) {
			sc.remove(key, staging)
			wg.Done()
		}(sc)
	}
	u.local.remove(key, staging)
	wg.Wait()
}

type LoadOpt func(*loadOptions)

type Source int

const (
	sourceLocal Source = iota
	sourceRemote
	sourcePeer
	sourceGPFS // cacheBelow compares sources, ensure gpfs is the largest(most expensive)
)

func (s Source) String() string {
	switch s {
	case sourceLocal:
		return "local"
	case sourceGPFS:
		return "gpfs"
	case sourcePeer:
		return "peer"
	case sourceRemote:
		return "remote"
	default:
		return fmt.Sprintf("unknown(%d)", s)
	}
}

type loadOptions struct {
	cacheRoot *string
	source    *Source
	readers   **atomic.Int64
	inStage   *bool
	inode     meta.Ino
	len       int
	off       int
}

func WithCacheRoot(root *string) LoadOpt {
	return func(opts *loadOptions) {
		opts.cacheRoot = root
	}
}

func WithCacheSource(src *Source) LoadOpt {
	return func(opts *loadOptions) {
		opts.source = src
	}
}

func WithCacheReaders(readers **atomic.Int64) LoadOpt {
	return func(opts *loadOptions) {
		opts.readers = readers
	}
}

func WithInStage(inStage *bool) LoadOpt {
	return func(opts *loadOptions) {
		opts.inStage = inStage
	}
}

func WithInode(inode meta.Ino) LoadOpt {
	return func(opts *loadOptions) {
		opts.inode = inode
	}
}

func WithLength(len int) LoadOpt {
	return func(opts *loadOptions) {
		opts.len = len
	}
}

func WithOffset(off int) LoadOpt {
	return func(opts *loadOptions) {
		opts.off = off
	}
}

const cacheReadTimeo = 3 * time.Second // otherwise, megatron will throw "Dataloader queue drained"

func (u *UnionCache) load(key string, opts ...LoadOpt) (ReadCloser, error) {
	options := &loadOptions{}
	for _, opt := range opts {
		opt(options)
	}
	if u.local.hasCapacity() {
		u.local.loaders.Add(1)
		if rc, err := u.local.load(key, opts...); err == nil {
			u.local.loaders.Add(-1)
			if options.source != nil {
				*options.source = u.local.source
			}
			if options.readers != nil {
				*options.readers = u.local.readers
			}
			return rc, err
		}
		u.local.loaders.Add(-1)
	}
	for _, sc := range u.shared { // We don't use GPFS now, so it's better to query sequentially.
		if !sc.hasCapacity() {
			continue
		}
		sc.loaders.Add(1)
		if rc, err := sc.load(key, opts...); err == nil {
			sc.loaders.Add(-1)
			if options.source != nil {
				*options.source = sc.source
			}
			if options.readers != nil {
				*options.readers = sc.readers
			}
			return rc, err
		}
		sc.loaders.Add(-1)
	}
	return nil, errNotCached
}

func (cl CacheLayer) hasCapacity() bool {
	// if cl.writeback { // TODO: always allow when writeback is enabled, we should always search the shared cache to avoid 404 in oss, which may cause EIO
	// 	return true
	// }
	// to avoid `runtime: program exceeds 10000-thread limit`, go has a limit of 10000 pthreads
	if cl.loaders.Load()+cl.readers.Load() < int64(cl.maxConcurrency) {
		return true
	}
	if cl.source != sourceLocal {
		logger.Warnf("Too many cache loaders(%d)/readers(%d) for %s, max %d", cl.loaders.Load(), cl.readers.Load(), cl.source, cl.maxConcurrency)
	}
	return false
}

// 1. when file not exist, `stat` and `open` are almost the same
// 2. when file exist, `stat` is 66x faster than `open` in gpfs(11ms vs 729ms)
func (u *UnionCache) exist(key string, opts ...LoadOpt) (loc string, ok bool) {
	// used by peer cache server, prefer serving from local
	// TODO: also used by warmup, should only consider shared cache?
	if u.local.hasCapacity() {
		u.local.loaders.Add(1)
		loc, ok = u.local.exist(key, opts...)
		u.local.loaders.Add(-1)
		if ok {
			return loc, ok
		}
	}
	for _, sc := range u.shared { // so that location of larger gpfs cache returned first
		if !sc.hasCapacity() {
			continue
		}
		sc.loaders.Add(1)
		loc, ok = sc.exist(key, opts...)
		sc.loaders.Add(-1)
		if ok {
			return loc, ok
		}
	}
	return
}

func (u *UnionCache) uploaded(key string, size int) {
	if len(u.shared) == 0 { // choose the same cache as stage
		u.local.uploaded(key, size)
	} else {
		for _, sc := range append(u.shared, u.local) {
			if size >= sc.cacheThreshold && sc.writeback && sc.replicas != 0 {
				sc.uploaded(key, size) // TODO: not exactly the same as stage
			}
		}
	}
}

func (u *UnionCache) stage(key string, data []byte, tierID uint8) (localPath string, stageErr error) {
	if len(u.shared) == 0 {
		return u.local.stage(key, data, tierID)
	}
	stageErr = errStageUnsupported
	for _, sc := range u.shared {
		if !sc.writeback || sc.replicas == 0 {
			continue
		}
		if len(data) < sc.cacheThreshold {
			if stageErr == errStageUnsupported {
				stageErr = errStageTooSmall
			}
			continue
		}
		_, stageErr = sc.stage(key, data, tierID)
		if stageErr == nil {
			return RemoteCachePrefix, nil
		}
		logger.Warnf("Stage %s to %s failed: %v", key, sc.source, stageErr)
	}
	return RemoteCachePrefix, stageErr
}

func (u *UnionCache) removeStage(key string) error {
	var wg sync.WaitGroup
	for _, sc := range u.shared {
		wg.Add(1)
		go func(sc CacheManager) {
			if err := sc.removeStage(key); err != nil {
				logger.Warnf("Failed to remove stage %q from shared cache: %v", key, err)
			}
			wg.Done()
		}(sc)
	}
	err := u.local.removeStage(key)
	wg.Wait()
	return err
}

func (u *UnionCache) stats() (int64, int64) {
	for _, sc := range u.shared {
		sc.stats() // trigger updating
		sc.getMetrics().cacheLoaders.Set(float64(sc.loaders.Load()))
		sc.getMetrics().cacheReaders.Set(float64(sc.readers.Load()))
	}
	u.local.getMetrics().cacheLoaders.Set(float64(u.local.loaders.Load()))
	u.local.getMetrics().cacheReaders.Set(float64(u.local.readers.Load()))
	return u.local.stats()
}

func (u *UnionCache) usedMemory() int64 {
	l := u.local.usedMemory()
	for _, sc := range u.shared {
		l += sc.usedMemory()
	}
	return l
}

func (u *UnionCache) isEmpty() bool {
	return false
}

func (u *UnionCache) getMetrics() *cacheManagerMetrics {
	for _, sc := range u.shared { // `uploadStagingFile` expects to update the writeback metrics
		if sc.writeback {
			return sc.getMetrics()
		}
	}
	return u.local.getMetrics()
}

var _ CacheManager = &UnionCache{} // we have type assert against *UnionCache

type StageMarshaler interface {
	StageKeys() (string, []map[string]interface{})
}

var (
	_ StageMarshaler = &cacheManager{}
	_ StageMarshaler = &gpfsMountCache{}
)

func (u *UnionCache) MarshalStageKeys() ([]byte, error) {
	unionJson := make(map[string]json.RawMessage)
	for _, sc := range append([]CacheLayer{u.local}, u.shared...) {
		if sk, ok := sc.CacheManager.(StageMarshaler); ok {
			loc, keys := sk.StageKeys()
			keyJson, err := json.Marshal(keys)
			if err != nil {
				return nil, err
			}
			unionJson[loc] = keyJson
		}
	}
	return json.Marshal(unionJson)
}

type UnionFile struct {
	uc        *UnionCache
	cacheRoot *string
	fullRead  bool
}

type RecordingFile struct { // All those efforts just to offload from GPFS to local cache, reducing load on GPFS and improve IOPS performance.
	*os.File
	page         *Page
	physicalSize int
	logicalSize  int
	uc           *UnionCache
	key          string
}

func (rf *RecordingFile) Read(p []byte) (int, error) {
	n, err := rf.File.Read(p)
	if n > 0 {
		rf.page.Data = append(rf.page.Data, p[:n]...)
	}
	return n, err
}

func (rf *RecordingFile) Close() error {
	err := rf.File.Close()
	if err == nil && rf.page != nil {
		if len(rf.page.Data) == rf.physicalSize {
			checksumLength := ((rf.logicalSize-1)/csBlock + 1) * 4
			if rf.uc.config.CacheChecksum != CsNone && rf.physicalSize != checksumLength+rf.logicalSize {
				logger.Errorf("Key %s: expected size %d, but got %d (logical size %d, checksum length %d)", rf.key, rf.physicalSize, len(rf.page.Data), rf.logicalSize, checksumLength)
			} else {
				rf.page.Data = rf.page.Data[:rf.logicalSize] // TODO: also check the checksum footer?
				rf.uc.local.cache(rf.key, rf.page, false, false)
			}
		} else { // maybe client terminates request due to a timeout
			logger.Warnf("Will not cache key %s to local cache: expected size %d, but got %d", rf.key, rf.physicalSize, len(rf.page.Data))
		}
	}
	if rf.page != nil {
		rf.page.Release()
		rf.page = nil
	}
	return err
}

func (uf *UnionFile) Open(key string) (fs.File, error) {
	source := sourceLocal
	rc, err := uf.uc.load(key, WithCacheRoot(uf.cacheRoot), WithCacheSource(&source)) // tricky: donot specify inode to avoid reading from peers
	if err == nil {
		switch cr := rc.(type) {
		case *cacheFile:
			if uf.fullRead && cr.size > 0 && cr.length > 0 && source == sourceGPFS {
				page := NewOffPage(int(cr.size))
				page.Data = page.Data[:0] // will use append to fill data
				return &RecordingFile{File: cr.File, page: page, physicalSize: int(cr.size), logicalSize: cr.length, uc: uf.uc, key: key}, err
			}
			return cr.File, err
		case *pageReader:
			return cr, nil
		default:
			logger.Warnf("open chunk cache: unexpected type %T", cr)
		}
	} else if err != errNotCached {
		logger.Warnf("Load cache %s: %s", key, err)
	}
	return nil, fs.ErrNotExist // will support PageReader later
}

var (
	registeredPaths sync.Map
	httpConcurrency atomic.Int64
)

const (
	cacheUrlPrefix  = "cache"
	inStageHeader   = "X-In-Stage"
	cacheRootHdr    = "X-Cache-Root"
	tooManyRequests = http.StatusTooManyRequests
	keyNotCached    = http.StatusNotFound
)

func (u *UnionCache) registerHttpHandler(reg prometheus.Registerer) {
	if u.config.UUID == "" {
		logger.Warnf("Empty UUID for cache, skip registering http handler")
		return
	}

	pathPrefix := fmt.Sprintf("/%s/%s/%s", cacheUrlPrefix, u.config.UUID, cacheDir)
	if _, loaded := registeredPaths.LoadOrStore(pathPrefix, struct{}{}); loaded { // To avoid multiple registrations panic in gateway
		logger.Debugf("Path %q is already registered, skipping", pathPrefix)
		return
	}

	pc := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "peer_cache_server_detail_hist_seconds",
		Help:    "Histogram of response latency (seconds) of peer cache server",
		Buckets: prometheus.ExponentialBuckets(0.0001, 2, 15),
	}, []string{"method", "cache_dir"})
	if reg != nil {
		reg.MustRegister(pc)
	}

	http.HandleFunc(pathPrefix+"staging", func(w http.ResponseWriter, r *http.Request) {
		jsonData, err := u.MarshalStageKeys()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(jsonData)
	})
	http.Handle(pathPrefix+"/", http.StripPrefix(pathPrefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if httpConcurrency.Load() > 1000 { // too many concurrency causes gpfs hang
			http.Error(w, "", tooManyRequests)
			return
		}
		httpConcurrency.Add(1)
		defer httpConcurrency.Add(-1)
		start := time.Now()
		k := strings.TrimLeft(r.URL.Path, "/")
		cacheRoot := "unknown"
		if r.Method == http.MethodHead { // reduce syscalls for HEAD
			inStage := false
			_, ok := u.exist(k, WithCacheRoot(&cacheRoot), WithInStage(&inStage))
			if !ok {
				w.WriteHeader(keyNotCached)
			} else {
				w.Header().Set(cacheRootHdr, cacheRoot)
				w.Header().Set(inStageHeader, strconv.FormatBool(inStage))
			}
		} else if r.Method == http.MethodGet {
			ufs := UnionFile{uc: u, cacheRoot: &cacheRoot,
				fullRead: r.Header.Get("Range") == "bytes=0-"} // only `cacheBelow` on FULL read
			w.Header().Set("Content-Type", "application/octet-stream") // preset to avoid std from introducing an extra `Read`
			http.FileServerFS(&ufs).ServeHTTP(w, r)                    // FileServerFS handles byte range requests
			// TODO: need to handle inStage correctly
		} else {
			http.Error(w, "", http.StatusMethodNotAllowed)
			logger.Warnf("Unsupported method: %s", r.Method)
		}
		pc.WithLabelValues(r.Method, cacheRoot).Observe(time.Since(start).Seconds())
		logger.Debugf("Cache read request %s %s, range %s, cost %s", r.Method, r.URL.Path, r.Header.Get("Range"), time.Since(start))
	})))
}

func localCacheMaxConcurrency() int {
	// Avoid saturating local disk; use remote cache's higher bandwidth for excess reads to improve aggregate throughput.
	const def = 48
	v := os.Getenv("JFS_LOCAL_CACHE_MAX_CONCURRENCY")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		logger.Warnf("Failed to parse JFS_LOCAL_CACHE_MAX_CONCURRENCY=%q: %v, using default %d", v, err, def)
		return def
	}
	logger.Infof("Env overrides JFS_LOCAL_CACHE_MAX_CONCURRENCY=%d", n)
	return n
}

func newUnionCache(config *Config, reg prometheus.Registerer, uploader func(key, path string, force bool) bool) *UnionCache {
	uc := UnionCache{config: config}
	localConfig := *config
	if config.RemoteProvider != nil { // first - prefer remote cache
		uc.shared = append(uc.shared, newCacheLayer(newRemoteCache(config.RemoteProvider, config, reg), sourceRemote, config.Writeback, 0, 2, 1000))
		logger.Debugf("Using remote cache %q with %d providers", config.RemoteProvider.Cluster(), config.RemoteProvider.Size())
	} else if config.PeerCache { // only enable peer cache when we have to
		if config.CacheProvider == nil {
			logger.Warnf("Cache provider is not set, will disable peer cache")
		} else {
			uc.shared = append(uc.shared, newCacheLayer(newPeerCache(config.CacheProvider, config, reg), sourcePeer, false, cacheWriteDisabled, 0, 1000))
			logger.Debugf("Using peer cache")
		}
	}
	if config.SharedCache != "" { // second
		var scErr error
		if scErr = utils.WithTimeout(context.TODO(), func(ctx context.Context) error {
			start := time.Now()
			localConfig.Writeback = false // must disable writeback when shared cache is not ready
			if gpfsCache := newGpfsMountCache(config, reg, uploader); gpfsCache != nil {
				uc.shared = append(uc.shared, newCacheLayer(gpfsCache, sourceGPFS, config.Writeback, gpfsCacheThreshold, 3, 1000)) // donot block the startup if gpfs hangs, but allow it to be created later when gpfs is back to normal
			}
			if scErr != nil { // already timeout
				logger.Warnf("Cache dir %q costs %s to create", config.SharedCache, time.Since(start))
			}
			return nil
		}, time.Second*10); scErr != nil { // supervisor process only waits for 10s for mount process to start
			logger.Warnf("Failed to create shared cache %q: %v", config.SharedCache, scErr)
		}
	}
	if len(uc.shared) > 0 && config.CacheDir != "memory" {
		localConfig.CacheLargeWrite = true // they will be cleaned at last, so don't bother to cache more
		localConfig.CacheExpire = 5 * 24 * time.Hour
	}
	localReplicas := 1
	if config.CacheDir == "memory" || config.CacheDir == "/var/jfsCache" {
		localReplicas = 0
	}
	uc.local = newCacheLayer(newCacheManager(&localConfig, reg, uploader), sourceLocal, localConfig.Writeback, 0, localReplicas, localCacheMaxConcurrency())
	uc.registerHttpHandler(reg)
	return &uc
}
