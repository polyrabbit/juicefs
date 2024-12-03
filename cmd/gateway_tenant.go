package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "unsafe"

	"github.com/dustin/go-humanize"
	"github.com/gorilla/mux"
	gateway3 "github.com/juicedata/juicefs/pkg/gateway"
	"github.com/minio/minio-go/v7/pkg/tags"
	minio "github.com/minio/minio/cmd"
	xhttp "github.com/minio/minio/cmd/http"
	mlogger "github.com/minio/minio/cmd/logger"
	"github.com/minio/minio/pkg/auth"
	"github.com/minio/minio/pkg/bucket/policy"
	"github.com/minio/minio/pkg/rpc/json2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/puzpuzpuz/xsync/v3"
	"github.com/urfave/cli/v2"
)

//go:linkname globalHandlers github.com/minio/minio/cmd.globalHandlers
var globalHandlers []mux.MiddlewareFunc

//go:linkname globalHostID github.com/minio/minio/cmd.globalDeploymentID
var globalHostID string

//go:linkname globalActiveCred github.com/minio/minio/cmd.globalActiveCred
var globalActiveCred auth.Credentials

//go:linkname getReqAccessCred github.com/minio/minio/cmd.getReqAccessCred
func getReqAccessCred(r *http.Request, region string) (cred auth.Credentials)

type Domains []string

func (d Domains) match(host string) bool {
	for _, domain := range d {
		if strings.Contains(host, domain) { // Use Contains not HasSuffix to handle host:port cases
			return true
		}
	}
	return false
}

var (
	bucketDomains Domains
	router        = mux.NewRouter()
)

func init() {
	globalHandlers = append([]mux.MiddlewareFunc{tenantAuthHandler, volumeIndex}, globalHandlers...)

	index := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`
		<html>
			<head>
				<title>Input Volume or Bucket Name</title>
				<script type="text/javascript">
					function updateAction() {
						var volumeName = document.getElementById("volume_name").value;
						if(volumeName) {
							var form = document.getElementById("volumeForm");
							form.action = "/minio/" + volumeName;
						}
					}
				</script>
			</head>
			<body>
				<form id="volumeForm" action="/minio" method="get" onsubmit="updateAction()" autocomplete="on">
					<input type="text" id="volume_name" name="volume_name" required autocomplete="on" placeholder="Input Volume Name...">
					<button type="submit">Go</button>
				</form>
			</body>
		</html>`))
	}
	router.HandleFunc("/", index).Methods(http.MethodGet)
	router.HandleFunc("/minio/", index).Methods(http.MethodGet)

	router.HandleFunc("/api/metaurl/{volume}", func(w http.ResponseWriter, r *http.Request) { // Handcrafted http response
		vars := mux.Vars(r)
		volume := vars["volume"]
		w.Header().Set(xhttp.ContentType, "application/json")
		bytes, err := json.Marshal(json2.Error{Data: map[string]string{"metaurl": getMetaURL(volume)}})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			bytes, err = json.Marshal(json2.Error{Code: 1, Message: err.Error()})
			if err != nil {
				panic(err) // should not happen
			}
		}
		w.Write(bytes)
	}).Methods(http.MethodGet)
}

const (
	publicB  = "tikv://10.191.36.8:2379,10.191.36.77:2379,10.191.36.78:2379"
	publicA  = "redis://10.130.17.182:6379,10.130.17.179:6379,10.130.17.178:6379,10.130.17.181:6379,10.130.17.174:6379,10.130.17.180:6379"
	dataB    = "tikv://10.130.17.67:2379,10.130.17.68:2379,10.130.17.71:2379"
	publicQB = "tikv://10.201.36.116:2379,10.201.36.117:2379,10.201.36.120:2379"
	publicQY = "tikv://10.207.22.20:2379,10.207.20.52:2379,10.207.22.13:2379"
	publicQP = "tikv://10.208.131.5:2379,10.208.131.7:2379,10.208.131.6:2379"
)

var (
	fallbackMeta = publicB
)

var volumeMetas = map[string]string{
	"aoi":                         publicQB + "/aoi",
	"qibao-aoi":                   publicQB + "/qibao-aoi",
	"xialei":                      publicQB + "/xialei",
	"juicefs-csi-data-volumes":    publicA + "/4",
	"juicefs-csi-volumes":         publicA + "/6",
	"juicefs-hadoop":              dataB + "/juicefs-hadoop",
	"juicefs-hadoop-test":         dataB + "/juicefs-hadoop-test",
	"metrics-store":               publicA + "/7",
	"juicefs-mirrors-csi-volumes": publicB + "/mirrors-store",
	// others are in publicB
}

func getMetaURL(fsName string) string {
	if url, ok := volumeMetas[fsName]; ok {
		return url
	}
	if strings.HasPrefix(fsName, "qibao-") {
		return publicQB + "/" + fsName
	}
	if strings.HasPrefix(fsName, "data-") {
		return dataB + "/" + fsName
	}
	if strings.HasPrefix(fsName, "qy1-") {
		return publicQY + "/" + fsName
	}
	if strings.HasPrefix(fsName, "qp-") {
		return publicQP + "/" + fsName
	}
	return fallbackMeta + "/" + fsName
}

func getSite(fsName string) string {
	meta := getMetaURL(fsName)
	if strings.HasPrefix(meta, publicA) {
		return "basemind"
	}
	return "shaipower"
}

func volumeIndex(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		statsWriter := mlogger.NewResponseWriter(w)

		// 1. empty region means using region from request
		// 2. prefill IAMSys.iamUsersMap cache so following auth check passes. eg. web.ServerInfo
		cred := getReqAccessCred(r, "")
		user := cred.AccessKey
		if globalActiveCred.AccessKey != cred.AccessKey && cred.AccessKey != "" {
			if u, _ := FindUserName(r.Context(), cred.AccessKey); u != "" {
				user = u
			}
		}

		if !bucketDomains.match(r.Host) && router.Match(r, &mux.RouteMatch{}) { // Bucket name not in domain && hit pre-defined routes
			router.ServeHTTP(statsWriter, r)
		} else {
			h.ServeHTTP(statsWriter, r)
		}
		requestSize := uint64(r.ContentLength)
		if r.ContentLength == -1 {
			requestSize = 0
		}
		rangeHeader := w.Header().Get(xhttp.ContentRange)
		if rangeHeader != "" {
			rangeHeader = "(" + rangeHeader + ")"
		}
		logger.Infof("%s %s%s, user=%s, src_ip=%s, req_size=%s, resp_size=%s%s, req_id=%s, code=%d, cost=%s",
			r.Method, r.Host, r.URL.RequestURI(), user, r.RemoteAddr, humanize.IBytes(requestSize),
			humanize.IBytes(uint64(statsWriter.Size())), rangeHeader, w.Header().Get(xhttp.AmzRequestID), statsWriter.StatusCode, time.Since(start))
	})
}

type wrappedGateway struct {
	minio.ObjectLayer
	lastAccess atomic.Int64
	gatherer   prometheus.Gatherer
}

type tenantGateway struct {
	gateway3.JfsObjects
	cliCtx      *cli.Context
	jfsGateways *xsync.MapOf[string, *wrappedGateway] // Use pointer to so I can modify later
}

func NewTenantGateway(c *cli.Context) minio.ObjectLayer {
	tgw := &tenantGateway{cliCtx: c, jfsGateways: xsync.NewMapOf[string, *wrappedGateway]()}
	localMetaPath := "/dev/shm/.jfsGateway"
	if _, err := os.Stat(localMetaPath); err != nil {
		localMetaPath = "/tmp/.jfsGateway"
	}
	localMetadata, err := minio.NewFSObjectLayer(localMetaPath)
	if err != nil {
		panic(err)
	}
	if h, err := os.Hostname(); err != nil {
		logger.Warnf("Failed to get hostname: %v", err)
	} else {
		globalHostID = h // shown in ErrorResponse
	}

	localGateway := &wrappedGateway{ObjectLayer: localMetadata}
	localGateway.lastAccess.Store(time.Now().Unix())
	tgw.jfsGateways.Store(minio.MinioMetaBucket, localGateway)
	go tgw.cleanStaledFS()
	exposeMetrics(c, prometheus.DefaultRegisterer, tgw) // DefaultRegisterer just acts as a placeholder, no one reads it
	return tgw
}

var fsCreateMu sync.Mutex

func (t *tenantGateway) getOrCreateFS(ctx context.Context, fsName string) (minio.ObjectLayer, error) {
	if strings.HasPrefix(fsName, minio.MinioMetaBucket+"/") {
		fsName = minio.MinioMetaBucket
	}
	if fs, ok := t.jfsGateways.Load(fsName); ok {
		fs.lastAccess.Store(time.Now().Unix())
		return fs.ObjectLayer, nil
	}

	fsCreateMu.Lock() // TODO: should use a segment lock
	defer fsCreateMu.Unlock()
	if fs, ok := t.jfsGateways.Load(fsName); ok { // maybe someone else created it
		fs.lastAccess.Store(time.Now().Unix())
		return fs.ObjectLayer, nil
	}

	c := t.cliCtx
	listenAddr := c.Args().Get(0)
	conf, jfs, gatherer, err := t.initJfs(c, "s3gateway", fsName, listenAddr)
	if err != nil {
		return nil, err
	}
	umask, err := strconv.ParseUint(c.String("umask"), 8, 16)
	if err != nil {
		return nil, fmt.Errorf("invalid umask %s: %w", c.String("umask"), err)
	}

	jfsGateway, err := gateway3.NewJFSGateway(jfs,
		conf,
		&gateway3.Config{
			Bucket:      fsName,
			MultiBucket: c.Bool("multi-buckets"),
			KeepEtag:    c.Bool("keep-etag"),
			Umask:       uint16(umask),
			ObjTag:      c.Bool("object-tag"),
			ReadOnly:    c.Bool("read-only"),
		})
	if err != nil {
		return nil, err
	}
	if c.IsSet("read-only") {
		os.Setenv("JUICEFS_META_READ_ONLY", "1")
	}
	logger.Infof("Created gateway for %s", fsName)
	fs := &wrappedGateway{ObjectLayer: jfsGateway, gatherer: gatherer}
	fs.lastAccess.Store(time.Now().Unix())
	t.jfsGateways.Store(fsName, fs)
	return jfsGateway, nil
}

func (t *tenantGateway) cleanStaledFS() {
	const oneDayAgo = 24 * time.Hour
	for range time.Tick(oneDayAgo) {
		closedOnce := false
		t.jfsGateways.Range(func(fsName string, fs *wrappedGateway) bool {
			if time.Since(time.Unix(fs.lastAccess.Load(), 0)) > 3*oneDayAgo {
				if gw, exists := t.jfsGateways.LoadAndDelete(fsName); exists {
					gw.ObjectLayer.Shutdown(context.Background())
					logger.Infof("Closed gateway for %s", fsName)
					closedOnce = true
				}
			}
			return true
		})
		if t.jfsGateways.Size() == 0 && closedOnce {
			os.Exit(3) // Restart process to release all goroutines
		}
	}
}

func (t *tenantGateway) MakeBucketWithLocation(ctx context.Context, bucket string, opts minio.BucketOptions) error {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return err
	} else {
		return fs.MakeBucketWithLocation(ctx, bucket, opts)
	}
}

func (t *tenantGateway) GetBucketInfo(ctx context.Context, bucket string) (bucketInfo minio.BucketInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.BucketInfo{}, err
	} else {
		return fs.GetBucketInfo(ctx, bucket)
	}
}

func (t *tenantGateway) ListBuckets(ctx context.Context) (buckets []minio.BucketInfo, err error) {
	return []minio.BucketInfo{}, nil
}

func (t *tenantGateway) DeleteBucket(ctx context.Context, bucket string, forceDelete bool) error {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return err
	} else {
		return fs.DeleteBucket(ctx, bucket, forceDelete)
	}
}

func (t *tenantGateway) ListObjects(ctx context.Context, bucket, prefix, marker, delimiter string, maxKeys int) (result minio.ListObjectsInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ListObjectsInfo{}, err
	} else {
		return fs.ListObjects(ctx, bucket, prefix, marker, delimiter, maxKeys)
	}
}

func (t *tenantGateway) ListObjectsV2(ctx context.Context, bucket, prefix, continuationToken, delimiter string, maxKeys int, fetchOwner bool, startAfter string) (result minio.ListObjectsV2Info, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ListObjectsV2Info{}, err
	} else {
		return fs.ListObjectsV2(ctx, bucket, prefix, continuationToken, delimiter, maxKeys, fetchOwner, startAfter)
	}
}

func (t *tenantGateway) Walk(ctx context.Context, bucket, prefix string, results chan<- minio.ObjectInfo, opts minio.ObjectOptions) error {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return err
	} else {
		return fs.Walk(ctx, bucket, prefix, results, opts)
	}
}

var userIdentityPath = regexp.MustCompile(`config/iam/users/(\w+)/identity.json`)

func (t *tenantGateway) GetObjectNInfo(ctx context.Context, bucket, object string, rs *minio.HTTPRangeSpec, h http.Header, lockType minio.LockType, opts minio.ObjectOptions) (reader *minio.GetObjectReader, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return nil, err
	} else {
		if bucket == minio.MinioMetaBucket {
			if match := userIdentityPath.FindStringSubmatch(object); len(match) == 2 {
				// Will MINIO_REFRESH_IAM_INTERVAL cleanup cache?
				user, err := FindUserByAccessKey(ctx, match[1]) // not known target bucket yet
				if err != nil {
					logger.Warnf("Unable to get user identity %q, %v", match[1], err)
					return nil, err
				}
				if ubytes, err := json.Marshal(user); err != nil {
					logger.Warnf("Unable to marshal user identity, %#v, err: %v", user, err)
					return nil, err
				} else {
					return minio.NewGetObjectReaderFromReader(bytes.NewReader(ubytes), minio.ObjectInfo{}, opts, func() {})
				}
			}
		}
		return fs.GetObjectNInfo(ctx, bucket, object, rs, h, lockType, opts)
	}
}

func (t *tenantGateway) GetObjectInfo(ctx context.Context, bucket, object string, opts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.GetObjectInfo(ctx, bucket, object, opts)
	}
}

func (t *tenantGateway) PutObject(ctx context.Context, bucket, object string, data *minio.PutObjReader, opts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.PutObject(ctx, bucket, object, data, opts)
	}
}

func (t *tenantGateway) CopyObject(ctx context.Context, srcBucket, srcObject, destBucket, destObject string, srcInfo minio.ObjectInfo, srcOpts, dstOpts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	// cross-tenant src/dst are different JFS filesystems on different meta clusters;
	// this gateway loads only one FS per request, so disable server-side copy instead of
	// throwing a strange error
	if srcBucket != destBucket {
		return minio.ObjectInfo{}, minio.NotImplemented{}
	}
	if fs, err := t.getOrCreateFS(ctx, srcBucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.CopyObject(ctx, srcBucket, srcObject, destBucket, destObject, srcInfo, srcOpts, dstOpts)
	}
}

func (t *tenantGateway) DeleteObject(ctx context.Context, bucket, object string, opts minio.ObjectOptions) (minio.ObjectInfo, error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.DeleteObject(ctx, bucket, object, opts)
	}
}

func (t *tenantGateway) DeleteObjects(ctx context.Context, bucket string, objects []minio.ObjectToDelete, opts minio.ObjectOptions) ([]minio.DeletedObject, []error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return nil, []error{err}
	} else {
		return fs.DeleteObjects(ctx, bucket, objects, opts)
	}
}

func (t *tenantGateway) ListMultipartUploads(ctx context.Context, bucket, prefix, keyMarker, uploadIDMarker, delimiter string, maxUploads int) (result minio.ListMultipartsInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ListMultipartsInfo{}, err
	} else {
		return fs.ListMultipartUploads(ctx, bucket, prefix, keyMarker, uploadIDMarker, delimiter, maxUploads)
	}
}

func (t *tenantGateway) NewMultipartUpload(ctx context.Context, bucket, object string, opts minio.ObjectOptions) (uploadID string, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return "", err
	} else {
		return fs.NewMultipartUpload(ctx, bucket, object, opts)
	}
}

func (t *tenantGateway) CopyObjectPart(ctx context.Context, srcBucket, srcObject, destBucket, destObject string, uploadID string, partID int, startOffset int64, length int64, srcInfo minio.ObjectInfo, srcOpts, dstOpts minio.ObjectOptions) (info minio.PartInfo, err error) {
	if srcBucket != destBucket {
		return minio.PartInfo{}, minio.NotImplemented{}
	}
	if fs, err := t.getOrCreateFS(ctx, srcBucket); err != nil {
		return minio.PartInfo{}, err
	} else {
		return fs.CopyObjectPart(ctx, srcBucket, srcObject, destBucket, destObject, uploadID, partID, startOffset, length, srcInfo, srcOpts, dstOpts)
	}
}

func (t *tenantGateway) PutObjectPart(ctx context.Context, bucket, object, uploadID string, partID int, data *minio.PutObjReader, opts minio.ObjectOptions) (info minio.PartInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.PartInfo{}, err
	} else {
		return fs.PutObjectPart(ctx, bucket, object, uploadID, partID, data, opts)
	}
}

func (t *tenantGateway) GetMultipartInfo(ctx context.Context, bucket, object, uploadID string, opts minio.ObjectOptions) (info minio.MultipartInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.MultipartInfo{}, err
	} else {
		return fs.GetMultipartInfo(ctx, bucket, object, uploadID, opts)
	}
}

func (t *tenantGateway) ListObjectParts(ctx context.Context, bucket, object, uploadID string, partNumberMarker int, maxParts int, opts minio.ObjectOptions) (result minio.ListPartsInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ListPartsInfo{}, err
	} else {
		return fs.ListObjectParts(ctx, bucket, object, uploadID, partNumberMarker, maxParts, opts)
	}
}

func (t *tenantGateway) AbortMultipartUpload(ctx context.Context, bucket, object, uploadID string, opts minio.ObjectOptions) error {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return err
	} else {
		return fs.AbortMultipartUpload(ctx, bucket, object, uploadID, opts)
	}
}

func (t *tenantGateway) CompleteMultipartUpload(ctx context.Context, bucket, object, uploadID string, uploadedParts []minio.CompletePart, opts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.CompleteMultipartUpload(ctx, bucket, object, uploadID, uploadedParts, opts)
	}
}

func (t *tenantGateway) SetBucketPolicy(ctx context.Context, bucket string, policy *policy.Policy) error {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return err
	} else {
		return fs.SetBucketPolicy(ctx, bucket, policy)
	}
}

func (t *tenantGateway) GetBucketPolicy(ctx context.Context, bucket string) (*policy.Policy, error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return nil, err
	} else {
		return fs.GetBucketPolicy(ctx, bucket)
	}
}

func (t *tenantGateway) DeleteBucketPolicy(ctx context.Context, bucket string) error {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return err
	} else {
		return fs.DeleteBucketPolicy(ctx, bucket)
	}
}

func (t *tenantGateway) PutObjectTags(ctx context.Context, bucket string, s2 string, s3 string, options minio.ObjectOptions) (minio.ObjectInfo, error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.PutObjectTags(ctx, bucket, s2, s3, options)
	}
}

func (t *tenantGateway) GetObjectTags(ctx context.Context, bucket string, s2 string, options minio.ObjectOptions) (*tags.Tags, error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return nil, err
	} else {
		return fs.GetObjectTags(ctx, bucket, s2, options)
	}
}

func (t *tenantGateway) DeleteObjectTags(ctx context.Context, bucket string, s2 string, options minio.ObjectOptions) (minio.ObjectInfo, error) {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		return minio.ObjectInfo{}, err
	} else {
		return fs.DeleteObjectTags(ctx, bucket, s2, options)
	}
}

func (t *tenantGateway) NewNSLock(bucket string, objects ...string) minio.RWLocker {
	if fs, err := t.getOrCreateFS(ctx, bucket); err != nil {
		// Just a placeholder
		return minio.NewNSLock(false).NewNSLock(nil, bucket, objects...)
	} else {
		return fs.NewNSLock(bucket, objects...)
	}
}

func (t *tenantGateway) Shutdown(ctx context.Context) error {
	t.jfsGateways.Range(func(fsName string, fs *wrappedGateway) bool {
		if gw, exists := t.jfsGateways.LoadAndDelete(fsName); exists {
			gw.ObjectLayer.Shutdown(context.Background())
		}
		return true
	})
	return nil
}

var _ minio.ObjectLayer = (*tenantGateway)(nil)
