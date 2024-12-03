package cmd

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcli "github.com/minio/cli"
	"github.com/minio/minio-go/v7/pkg/signer"
	minio "github.com/minio/minio/cmd"
	"github.com/puzpuzpuz/xsync/v3"
)

func TestGatewayPermission(t *testing.T) {
	t.Run("cache expiry", func(t *testing.T) {
		var mu sync.Mutex
		permission, status, calls := "READWRITE", http.StatusOK, 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"permission":%q}`, permission)
		}))
		defer server.Close()
		client := &AuthClient{BucketAdmin: server.URL + "/", permissionCache: xsync.NewMapOf[string, permissionEntry]()}
		for _, step := range []struct {
			permission Permission
			expire     bool
			status     int
		}{
			{permissionReadWrite, false, 200},
			{permissionReadOnly, true, 200},
			{permissionDeny, true, 503},
			{permissionDeny, true, 200},
			{permissionReadWrite, true, 200},
		} {
			mu.Lock()
			permission, status = string(step.permission), step.status
			mu.Unlock()
			if step.expire {
				cached, _ := client.permissionCache.Load("user:volume-a")
				cached.expires = time.Now().Add(-time.Second)
				client.permissionCache.Store("user:volume-a", cached)
			}
			got, err := client.GetUserPermission(context.Background(), "user", "volume-a")
			if got != step.permission || (err != nil) != (step.status != 200) {
				t.Fatalf("permission=%s, error=%v, step=%+v", got, err, step)
			}
			if step.status == 200 {
				mu.Lock()
				status = http.StatusServiceUnavailable
				mu.Unlock()
				if got, err := client.GetUserPermission(context.Background(), "user", "volume-a"); err != nil || got != step.permission {
					t.Fatalf("cache hit: permission=%s, error=%v", got, err)
				}
			}
		}
		if _, err := client.GetUserPermission(context.Background(), "user", "volume-a"); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if calls != 6 {
			t.Fatalf("expected 6 lookups (including the failed fallback), got %d", calls)
		}
	})
}

func TestGatewayAuthorization(t *testing.T) {
	if address := os.Getenv("JFS_GATEWAY_AUTH_TEST_SERVER"); address != "" {
		directory := os.Getenv("JFS_GATEWAY_AUTH_TEST_DIR")
		endpoint := os.Getenv("JFS_GATEWAY_AUTH_TEST_PLATFORM") + "/"
		clientSet = map[string]*AuthClient{"shaipower": {
			Endpoint: endpoint, BucketAdmin: endpoint,
			permissionCache: xsync.NewMapOf[string, permissionEntry](),
		}}
		objects, err := minio.NewFSObjectLayer(filepath.Join(directory, "data"))
		if err != nil {
			t.Fatal(err)
		}
		gateway := &tenantGateway{jfsGateways: xsync.NewMapOf[string, *wrappedGateway]()}
		for _, bucket := range []string{minio.MinioMetaBucket, "volume-a", "volume-b"} {
			gateway.jfsGateways.Store(bucket, &wrappedGateway{ObjectLayer: objects})
		}
		app := mcli.NewApp()
		app.Flags = append(minio.ServerFlags, minio.GlobalFlags...)
		app.Action = func(c *mcli.Context) error { minio.ServerMainForJFS(c, gateway); return nil }
		if err := app.Run([]string{"gateway-test", "--address", address, "--config-dir", filepath.Join(directory, "config"), "--quiet"}); err != nil {
			t.Fatal(err)
		}
		return
	}

	const secret = "gateway-test-secret"
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		switch parts[0] {
		case "accesskeys":
			if parts[1] != "reader" && parts[1] != "writer" && parts[1] != "service" && parts[1] != "denied" {
				http.NotFound(w, r)
				return
			}
			subjectType := "user"
			if parts[1] == "service" {
				subjectType = "service"
			}
			fmt.Fprintf(w, `{"result":{"id":%q,"secret":%q,"subject_id":%q,"subject_type":%q,"expire_at":%d}}`,
				parts[1], secret, parts[1], subjectType, time.Now().Add(time.Hour).Unix())
		case "users", "services":
			fmt.Fprintf(w, `{"result":{"name":%q}}`, parts[1])
		case "bucketadm":
			if parts[1] == "bucket" {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"code":5,"message":"Failed to find bucket."}`)
				return
			}
			user, bucket := r.URL.Query().Get("user"), r.URL.Query().Get("names")
			permission := permissionDeny
			if bucket == "volume-a" && (user == "reader" || user == "service") {
				permission = permissionReadOnly
			} else if bucket == "volume-a" && user == "writer" || bucket == "volume-b" && user == "reader" {
				permission = "ADMIN"
			}
			fmt.Fprintf(w, `{"entries":[{"name":%q,"category":"CLOUD_OSS","permission":%q}]}`, bucket, permission)
		default:
			http.NotFound(w, r)
		}
	}))
	defer platform.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	directory := t.TempDir()
	logPath := filepath.Join(directory, "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestGatewayAuthorization$", "-test.timeout=60s")
	child.Env = append(os.Environ(),
		"JFS_GATEWAY_AUTH_TEST_SERVER="+address,
		"JFS_GATEWAY_AUTH_TEST_DIR="+directory,
		"JFS_GATEWAY_AUTH_TEST_PLATFORM="+platform.URL,
		"MINIO_ROOT_USER=admin", "MINIO_ROOT_PASSWORD="+secret,
		"MINIO_POLICY_OPA_URL=", "MINIO_IAM_OPA_URL=", "JUICEFS_META_READ_ONLY=", "MINIO_DOMAIN=")
	child.Stdout, child.Stderr = logFile, logFile
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		child.Process.Kill()
		child.Wait()
		output, _ := os.ReadFile(logPath)
		if strings.Contains(string(output), "WARNING: DATA RACE") {
			t.Error("gateway reported a data race")
		}
		if t.Failed() {
			t.Logf("gateway output:\n%s", output)
		}
	}()
	endpoint := "http://" + address
	client := &http.Client{Timeout: 5 * time.Second}
	ready := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		response, err := client.Get(endpoint + "/minio/health/ready")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("gateway did not initialize")
	}

	request := func(method, path, body, user string, headers http.Header) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, endpoint+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for key, values := range headers {
			req.Header[key] = values
		}
		if body != "" {
			sum := md5.Sum([]byte(body))
			req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
		}
		if user != "" {
			req.Header.Set("X-Amz-Content-Sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(body))))
			req = signer.SignV4(*req, user, secret, "", "us-east-1")
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(data)
	}
	for _, bucket := range []string{"volume-a", "volume-b"} {
		if code, body := request("PUT", "/"+bucket, "", "admin", nil); code != 200 {
			t.Fatalf("create bucket: %d %s", code, body)
		}
	}
	if code, body := request("PUT", "/volume-a/object", "original", "writer", nil); code != 200 {
		t.Fatalf("seed: %d %s", code, body)
	}
	for _, tc := range []struct {
		user, method, path string
		code               int
	}{
		{"reader", "GET", "/volume-a/object", 200},
		{"reader", "HEAD", "/volume-a/object", 200},
		{"reader", "GET", "/volume-a?list-type=2", 200},
		{"service", "GET", "/volume-a/object", 200},
		{"denied", "GET", "/volume-a/object", 403},
		{"unknown", "GET", "/volume-a/object", 403},
		{"reader", "PUT", "/volume-b/object", 200},
		{"reader", "GET", "/", 200},
		{"admin", "PUT", "/volume-a/admin-object", 200},
	} {
		if code, body := request(tc.method, tc.path, "", tc.user, nil); code != tc.code {
			t.Errorf("%+v: %d %s", tc, code, body)
		}
	}
	for _, tc := range []struct {
		method, path string
		headers      http.Header
	}{
		{"PUT", "/volume-a/object", nil},
		{"DELETE", "/volume-a/object", nil},
		{"DELETE", "/volume-a", nil},
		{"POST", "/volume-a/object?uploads", nil},
		{"PUT", "/volume-a/object?uploadId=upload&partNumber=1", nil},
		{"POST", "/volume-a/object?uploadId=upload", nil},
		{"DELETE", "/volume-a/object?uploadId=upload", nil},
		{"PUT", "/volume-a?policy", nil},
		{"DELETE", "/volume-a?policy", nil},
		{"PUT", "/volume-a/object?tagging", nil},
		{"DELETE", "/volume-a/object?tagging", nil},
		{"PUT", "/volume-a/copy", http.Header{"X-Amz-Copy-Source": {"/volume-a/object"}}},
	} {
		if code, body := request(tc.method, tc.path, "", "reader", tc.headers); code != 403 || !strings.Contains(body, "AccessDenied") {
			t.Errorf("readonly %+v: %d %s", tc, code, body)
		}
	}
	if code, body := request("POST", "/volume-a?delete", `<Delete><Object><Key>object</Key></Object></Delete>`, "reader", nil); code != 200 || !strings.Contains(body, "AccessDenied") {
		t.Errorf("batch delete: %d %s", code, body)
	}
	var workers sync.WaitGroup
	for i := range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			path := fmt.Sprintf("/volume-a/concurrent-%d", i)
			if code, body := request("PUT", path, "writer", "writer", nil); code != 200 {
				t.Errorf("concurrent writer: %d %s", code, body)
			}
			if code, body := request("PUT", path, "reader", "reader", nil); code != 403 {
				t.Errorf("concurrent reader: %d %s", code, body)
			}
		}()
	}
	workers.Wait()

	web := func(method, params, token string) map[string]json.RawMessage {
		t.Helper()
		headers := http.Header{"User-Agent": {"Mozilla/5.0"}, "Content-Type": {"application/json"}}
		if token != "" {
			headers.Set("Authorization", "Bearer "+token)
		}
		code, body := request("POST", "/minio/webrpc", fmt.Sprintf(`{"id":1,"jsonrpc":"2.0","method":%q,"params":%s}`, method, params), "", headers)
		var result map[string]json.RawMessage
		if code != 200 || json.Unmarshal([]byte(body), &result) != nil {
			t.Fatalf("web %s: %d %s", method, code, body)
		}
		return result
	}
	result := web("web.Login", fmt.Sprintf(`{"username":"reader","password":%q}`, secret), "")
	var login struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(result["result"], &login) != nil || login.Token == "" {
		t.Fatalf("login: %s", result)
	}
	result = web("web.ListObjects", `{"bucketName":"volume-a","prefix":""}`, login.Token)
	var listing struct {
		Writable bool `json:"writable"`
	}
	if json.Unmarshal(result["result"], &listing) != nil || listing.Writable {
		t.Errorf("readonly listing: %s", result)
	}
	result = web("web.ListObjects", `{"bucketName":"volume-b","prefix":""}`, login.Token)
	if json.Unmarshal(result["result"], &listing) != nil || !listing.Writable {
		t.Errorf("readwrite listing: %s", result)
	}
	result = web("web.RemoveObject", `{"bucketname":"volume-a","objects":["object"]}`, login.Token)
	if string(result["error"]) == "null" || len(result["error"]) == 0 {
		t.Errorf("web delete allowed: %s", result)
	}
	if code, body := request("PUT", "/minio/upload/volume-a/object", "overwrite", "", http.Header{"User-Agent": {"Mozilla/5.0"}, "Authorization": {"Bearer " + login.Token}}); code != 403 {
		t.Errorf("web upload: %d %s", code, body)
	}
	if code, body := request("GET", "/volume-a/object", "", "writer", nil); code != 200 || body != "original" {
		t.Errorf("readonly operations changed data: %d %s", code, body)
	}
	if code, body := request("DELETE", "/volume-a/object", "", "writer", nil); code != 204 {
		t.Errorf("writer delete: %d %s", code, body)
	}
}
