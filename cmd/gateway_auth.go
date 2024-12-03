package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	_ "unsafe"

	"github.com/juicedata/juicefs/pkg/object"
	minio "github.com/minio/minio/cmd"
	"github.com/minio/minio/cmd/config/policy/opa"
	xhttp "github.com/minio/minio/cmd/http"
	"github.com/minio/minio/pkg/auth"
	iampolicy "github.com/minio/minio/pkg/iam/policy"
	xnet "github.com/minio/minio/pkg/net"
	"github.com/puzpuzpuz/xsync/v3"
)

//go:linkname globalPolicyOPA github.com/minio/minio/cmd.globalPolicyOPA
var globalPolicyOPA *opa.Opa

//go:linkname globalIAMSys github.com/minio/minio/cmd.globalIAMSys
var globalIAMSys *minio.IAMSys

var (
	akCache   *xsync.MapOf[string, *AccessKey]
	userCache *xsync.MapOf[string, *User]
	srvCache  *xsync.MapOf[string, *Service]
	clientSet map[string]*AuthClient
)

func init() {
	akCache = xsync.NewMapOf[string, *AccessKey]()
	userCache = xsync.NewMapOf[string, *User]()
	srvCache = xsync.NewMapOf[string, *Service]()

	clientSet = map[string]*AuthClient{
		// "basemind": {
		// 	Endpoint:        "https://platform.basemind.com/kapi/auth/",
		// 	BucketAdmin:     "http://bucketadm.alpha.oss.basemind.com/",
		// 	Key:             "eDhsN2N6cDU3cWxucDU5Omw1ODd0NWd0YjR2bmM1bQ==",
		// 	permissionCache: xsync.NewMapOf[string, permissionEntry](),
		// },
		"shaipower": {
			Endpoint:        "https://platform.shaipower.com/kapi/auth/",
			BucketAdmin:     "http://bucketadm.alpha.oss.shaipower.com/",
			Key:             "c3RncWhuZDlyOWM1Y3J4OnZjOWdraGhwMmtzNW5seA==",
			permissionCache: xsync.NewMapOf[string, permissionEntry](),
		},
	}
}

type ErrorBody struct {
	ErrorCode        string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (e ErrorBody) Error() string {
	return fmt.Sprintf("code: %s, desc: %s", e.ErrorCode, e.ErrorDescription)
}

type AccessKey struct {
	ID          string `json:"id"`
	SubjectID   string `json:"subject_id"`
	SubjectType string `json:"subject_type"`
	Secret      string `json:"secret"`
	ExpireAt    int64  `json:"expire_at"`
}

func (a *AccessKey) Expired() bool {
	return a.ExpireAt > 0 && a.ExpireAt < time.Now().Unix()
}

type BucketError struct {
	Code    int    `bson:"code" json:"code"`
	Message string `bson:"message" json:"message"`
}

type Permission string

const (
	permissionDeny      Permission = "DENY"
	permissionReadOnly  Permission = "READONLY"
	permissionReadWrite Permission = "READWRITE"
	permissionAdmin     Permission = "ADMIN"
)

type permissionEntry struct {
	permission Permission
	expires    time.Time
}

type BucketPermission struct {
	BucketError `json:",inline"`
	Permission  Permission `bson:"permission" json:"permission"`
}

type storageEntry struct {
	Name       string     `json:"name"`
	Category   string     `json:"category"`
	FSCluster  string     `json:"fs_cluster"`
	Permission Permission `json:"permission"`
}

type storageList struct {
	BucketError `json:",inline"`
	Entries     []storageEntry `json:"entries"`
}

type User struct {
	Name string `json:"name"`
}

type Service struct {
	Name string `json:"name"`
}

type ResponseBody struct {
	ErrorBody `json:",inline"`
	Result    interface{} `json:"result"`
}

type AuthClient struct {
	Endpoint        string
	BucketAdmin     string
	Key             string
	permissionCache *xsync.MapOf[string, permissionEntry]
}

func GetAuthClient(site string) *AuthClient {
	if c, ok := clientSet[site]; ok {
		return c
	}
	return clientSet["shaipower"]
}

func (c *AuthClient) authRequest(ctx context.Context, url string, result interface{}) error {
	var resp ResponseBody
	resp.Result = result
	err := c.httpRequest(ctx, url, &resp, nil)
	if err != nil {
		return err
	}
	if resp.ErrorDescription != "" {
		return resp
	}
	return nil
}

func (c *AuthClient) bucketRequest(ctx context.Context, url string, result interface{}) error {
	tenant := "shai"
	if strings.Contains(url, ".basemind.com") {
		tenant = "basemind"
	}
	return c.httpRequest(ctx, url, result, map[string][]string{"X-Kb-Extra-Tenant": {tenant}})
}

func (c *AuthClient) httpRequest(ctx context.Context, url string, result interface{}, header http.Header) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("failed to create http request: %w", err)
	}
	req.Header.Add("Authorization", "Basic "+c.Key)
	for k, v := range header {
		req.Header[k] = v
	}

	httpClient := object.GetHttpClient()
	res, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send http request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("received HTTP status %d", res.StatusCode)
	}
	if err = json.NewDecoder(res.Body).Decode(result); err != nil {
		return fmt.Errorf("failed to decode response body: %w, http code: %d", err, res.StatusCode)
	}
	return nil
}

func (c *AuthClient) GetUserName(ctx context.Context, ak string) (string, error) {
	akObj, err := c.getAccessKey(ctx, ak) // LIKELY
	if err != nil {
		return "", err
	}
	if akObj.SubjectType == "user" {
		u, err := c.getUser(ctx, akObj.SubjectID)
		if err != nil {
			return "", err
		}
		return u.Name, err
	} else if akObj.SubjectType == "service" {
		s, err := c.getService(ctx, akObj.SubjectID)
		if err != nil {
			return "", err
		}
		return s.Name, nil
	} else {
		return "", fmt.Errorf("unknown subject type %q of access key %q", akObj.SubjectType, ak)
	}
}

func (c *AuthClient) getAccessKey(ctx context.Context, ak string) (*AccessKey, error) { // same name in brainpp
	if ak == "" {
		return nil, fmt.Errorf("access key cannot be empty")
	}
	if akObj, ok := akCache.Load(ak); ok && !akObj.Expired() {
		return akObj, nil
	}
	start := time.Now()
	url := c.Endpoint + "accesskeys/" + ak
	var akObj AccessKey
	if err := c.authRequest(ctx, url, &akObj); err != nil {
		logger.Warnf("failed to get user by access key: %v, endpoint: %s", err, c.Endpoint)
		return nil, fmt.Errorf("failed to get user by access key: %w", err)
	}
	akCache.Store(ak, &akObj)
	logger.Infof("Get access key %s, costs: %s", ak, time.Since(start))
	return &akObj, nil
}

func (c *AuthClient) getUser(ctx context.Context, id string) (*User, error) {
	if id == "" {
		return nil, fmt.Errorf("user id cannot be empty")
	}
	if u, ok := userCache.Load(id); ok {
		return u, nil
	}
	start := time.Now()
	url := c.Endpoint + "users/" + id
	var user User
	if err := c.authRequest(ctx, url, &user); err != nil {
		logger.Warnf("failed to get user by id: %v, endpoint: %s", err, c.Endpoint)
		return nil, fmt.Errorf("failed to get user by id: %w", err)
	}
	userCache.Store(id, &user)
	logger.Infof("Get user %s, costs: %s", user.Name, time.Since(start))
	return &user, nil
}

func (c *AuthClient) getService(ctx context.Context, id string) (*Service, error) {
	if id == "" {
		return nil, fmt.Errorf("service id cannot be empty")
	}
	if srv, ok := srvCache.Load(id); ok {
		return srv, nil
	}
	start := time.Now()
	url := c.Endpoint + "services/" + id
	var srv Service
	if err := c.authRequest(ctx, url, &srv); err != nil {
		logger.Warnf("failed to get service by id: %v", err)
		return nil, fmt.Errorf("failed to get service by id: %w", err)
	}
	srvCache.Store(id, &srv)
	logger.Infof("Get service %s, costs: %s", srv.Name, time.Since(start))
	return &srv, nil
}

func (c *AuthClient) GetUserPermission(ctx context.Context, user, bucket string) (Permission, error) {
	if user == "" || bucket == "" {
		return permissionDeny, fmt.Errorf("user and bucket cannot be empty, user: %q, bucket: %q", user, bucket)
	}
	key := fmt.Sprintf("%s:%s", user, bucket)
	if cached, ok := c.permissionCache.Load(key); ok && time.Now().Before(cached.expires) {
		return cached.permission, nil
	}
	start := time.Now()
	cluster := "oss-bucket"
	q := url.Values{"user": {user}, "bucket": {bucket}, "ignore_state": {"true"}}
	ossBucket := c.BucketAdmin + "bucketadm/bucket?" + q.Encode()
	var perm BucketPermission
	if err := c.bucketRequest(ctx, ossBucket, &perm); err != nil || perm.Message != "" {
		// maybe the bucket is not managed by oss, try to check in file system storage endpoint
		logger.Infof("Bucket permission error from oss bucket endpoint:  error=%v, message=%s, key=%s", err, perm.Message, key)
		q := url.Values{"user": {user}, "names": {bucket}, "category": {"CLOUD_OSS"}, "page": {"1"}, "page_size": {"10"}}
		var storages storageList
		storageURL := c.BucketAdmin + "bucketadm/allstorages?" + q.Encode()
		if err := c.bucketRequest(ctx, storageURL, &storages); err != nil {
			logger.Warnf("Failed to list fs bucket permissions, error: %v, key=%s", err, key)
			return permissionDeny, fmt.Errorf("list storage permissions: %w", err)
		}
		if storages.Message != "" {
			logger.Warnf("Failed to list fs bucket permissions: %s, key=%s", storages.Message, key)
			return permissionDeny, fmt.Errorf("bucket permission error: %s", storages.Message)
		}
		perm.Permission = permissionDeny
		for _, entry := range storages.Entries {
			if entry.Name != bucket || entry.Category != "CLOUD_OSS" {
				continue
			}
			perm.Permission = entry.Permission
			cluster = entry.FSCluster
			break
		}
	}
	ttl := 5 * time.Minute
	switch perm.Permission {
	case permissionReadOnly:
		ttl = time.Hour
	case permissionReadWrite, permissionAdmin:
		ttl = 3 * time.Hour
	default:
		perm.Permission = permissionDeny
	}
	c.permissionCache.Store(key, permissionEntry{perm.Permission, start.Add(ttl)})
	logger.Infof("Check permission costs: %s, user=%s, bucket=%s, permission=%s, cluster=%s, ttl=%s", time.Since(start), user, bucket, perm.Permission, cluster, ttl)
	return perm.Permission, nil
}

func FindUserByAccessKey(ctx context.Context, ak string) (user *minio.UserIdentity, err error) {
	for _, client := range clientSet {
		var key *AccessKey
		if key, err = client.getAccessKey(ctx, ak); err == nil {
			return &minio.UserIdentity{Credentials: auth.Credentials{
				AccessKey: key.ID, SecretKey: key.Secret, Expiration: time.Unix(key.ExpireAt, 0),
			}}, nil
		}
	}
	return
}

func FindUserName(ctx context.Context, ak string) (name string, err error) {
	for _, client := range clientSet {
		if name, err = client.GetUserName(ctx, ak); err == nil {
			return name, nil
		}
	}
	return
}

var (
	tenantAuthOnce sync.Once
	tenantPolicy   = opa.New(opa.Args{
		URL:         &xnet.URL{Scheme: "http", Host: "tenant-policy.invalid"},
		Transport:   tenantPolicyTransport{},
		CloseRespFn: xhttp.DrainBody,
	})
)

func cleanPermissionCache() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-minio.GlobalServiceDoneCh:
			return
		case now := <-ticker.C:
			for _, client := range clientSet {
				client.permissionCache.Range(func(key string, entry permissionEntry) bool {
					if !now.Before(entry.expires) {
						// Recheck under the map lock: a request may have refreshed it.
						client.permissionCache.Compute(key, func(current permissionEntry, loaded bool) (permissionEntry, bool) {
							return current, !loaded || !now.Before(current.expires)
						})
					}
					return true
				})
			}
		}
	}
}

func tenantAuthHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// MinIO loads config before initializing IAM, overwriting globalPolicyOPA.
		if !globalIAMSys.Initialized() {
			http.Error(w, "Gateway authentication is initializing", http.StatusServiceUnavailable)
			return
		}
		tenantAuthOnce.Do(func() {
			globalPolicyOPA = tenantPolicy
			go cleanPermissionCache()
		})
		if globalPolicyOPA != tenantPolicy {
			http.Error(w, "Gateway authorization is unavailable", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// MinIO's OPA adapter calls this transport in process; no HTTP server is needed.
type tenantPolicyTransport struct{}

func (tenantPolicyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	var input struct{ Input iampolicy.Args }
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		return nil, err
	}
	allowed, err := authorize(r.Context(), input.Input)
	if err != nil {
		return nil, err
	}
	body := `{"result":false}`
	if allowed {
		body = `{"result":true}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func authorize(ctx context.Context, args iampolicy.Args) (bool, error) {
	if args.IsOwner {
		return true, nil
	}
	if args.AccountName == "" || !args.Action.IsValid() || args.Action == iampolicy.AllActions {
		return false, nil
	}
	// OPA replaces MinIO's STS/service-account policy evaluation.
	cred, ok := globalIAMSys.GetUser(args.AccountName)
	if !ok || cred.IsTemp() || cred.IsServiceAccount() {
		return false, nil
	}
	if args.BucketName == "" {
		return args.Action == iampolicy.ListAllMyBucketsAction, nil
	}
	client := GetAuthClient(getSite(args.BucketName))
	user, err := client.GetUserName(ctx, args.AccountName)
	if err != nil {
		return false, err
	}
	bucket := args.BucketName
	if bucket == "juicefs-hadoop" { // damn it!
		bucket = "juicefs-0-hadoop"
	}
	perm, err := client.GetUserPermission(ctx, user, bucket)
	if err != nil {
		return false, err
	}
	if perm == permissionReadWrite || perm == permissionAdmin {
		return true, nil
	}
	if perm == permissionReadOnly {
		switch args.Action {
		case iampolicy.GetBucketLocationAction, iampolicy.ListBucketAction, iampolicy.ListBucketVersionsAction,
			iampolicy.GetObjectAction, iampolicy.GetObjectVersionAction,
			iampolicy.GetObjectTaggingAction, iampolicy.GetObjectVersionTaggingAction,
			iampolicy.ListBucketMultipartUploadsAction, iampolicy.ListMultipartUploadPartsAction:
			return true, nil
		}
	}
	return false, nil
}
