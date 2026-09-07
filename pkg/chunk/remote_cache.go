package chunk

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	RemoteCachePrefix          = "remote"
	topoFingerprintHdr         = "x-topo-fingerprint"
	replicatedToHdr            = "x-replicated-to" // server echoes the addr it actually tee-replicated to; absence means tee did not happen
	crc32cChunksHeader         = "x-checksum-crc32c-chunks"
	largeIOThreshold           = 1 << 20 // 1 MiB
	clientCopyConcurrencyLimit = 10      // when in-flight client PUTs reach this, stage prefers server-side copy (1x egress) over parallel client copy (2x egress, lower latency)
)

type remoteCacheClient struct {
	http     *http.Client
	provider *meta.RemoteCacheProvider
	config   *Config
	metrics  *cacheManagerMetrics
	pcErrors *prometheus.CounterVec

	mu         sync.Mutex
	pending    chan remotePendingFile
	pages      map[string]*Page                   // not necessary when acting as a secondary cache, just keep it for now
	stagedKeys map[string]struct{}                // in case local disk has remaining staging blocks, keep track of only remote staging blocks to avoid negative metrics
	touched    *meta.SizedCache[string, struct{}] // to avoid touching repeatedly
	touchCh    chan string

	totalPages   int64
	inFlightPuts atomic.Int64 // counts all in-flight putCacheAt (stage + cache write); gates client vs server copy in stage write
}

// send issues req and refreshes the topology when the peer reports a different one or looks off the ring.
func (c *remoteCacheClient) send(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	var opErr *net.OpError
	if (errors.As(err, &opErr) && opErr.Op == "dial") ||
		(resp != nil && resp.StatusCode == http.StatusServiceUnavailable) {
		// Peer is unreachable or read-only/disk faulted; force refresh as its fingerprint may be stale.
		c.provider.RefreshIfNeeded("", "jcache://"+req.URL.Host)
	} else if resp != nil {
		if fp := resp.Header.Get(topoFingerprintHdr); fp != "" {
			c.provider.RefreshIfNeeded(fp, "jcache://"+req.URL.Host)
		}
	}
	return resp, err
}

func newRemoteCache(provider *meta.RemoteCacheProvider, config *Config, reg prometheus.Registerer) CacheManager {
	peerCfg := *config
	peerCfg.Writeback = false
	peerCfg.CacheDir = "remote"
	metrics := newCacheManagerMetrics(reg, "remote")
	pcErrors := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "peer_cache_client_detail_hist_seconds_count", // Changed from histogram to counter to reduce cardinality, but kept the original name for metrics and alerts compatibility
		Help: "peer cache client error counter",
	}, []string{"peer", "method", "error", "status"})
	if reg != nil {
		reg.MustRegister(pcErrors)
	}

	httpClient := *object.GetHttpClient() // to not modify the original client
	clone := httpClient.Transport.(*http.Transport).Clone()
	clone.MaxConnsPerHost = 30 // we have thousands of providers, to avoid exhausting ports (/proc/sys/net/ipv4/ip_local_port_range)
	clone.ExpectContinueTimeout = 200 * time.Millisecond
	originalDialer := clone.DialContext
	clone.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Second) // short connection timeout for remote cache
		defer cancel()
		return originalDialer(ctx, network, address)
	}
	httpClient.Transport = clone

	rc := &remoteCacheClient{
		http:     &httpClient,
		provider: provider,
		config:   &peerCfg,
		touched:  meta.NewSizedCache[string, struct{}](1000000, 24*time.Hour),
		metrics:  metrics,
		pcErrors: pcErrors,
	}

	// TODO: read/write buffer should not account for this case
	rc.pending = make(chan remotePendingFile, 1024) // ~10GiB memory for 8MiB blocks
	rc.pages = make(map[string]*Page)
	rc.stagedKeys = make(map[string]struct{})
	for i := 0; i < min(100, 5*(provider.Size()+1)); i++ {
		go rc.flusher()
	}
	// single-threaded toucher to update atime in remote cache
	rc.touchCh = make(chan string, 1024)
	go rc.toucher()
	return rc
}

func (c *remoteCacheClient) cache(key string, p *Page, force, dropCache bool) {
	if force {
		c.putCache(key, p.Data, true)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.pages[key]; ok {
		return
	}
	p.Acquire()
	c.pages[key] = p
	atomic.AddInt64(&c.totalPages, int64(cap(p.Data)))
	select {
	case c.pending <- remotePendingFile{key: key, page: p}:
	default:
		c.metrics.cacheDrops.Add(1)
		delete(c.pages, key)
		atomic.AddInt64(&c.totalPages, -int64(cap(p.Data)))
		p.Release()
	}
}

type remotePendingFile struct {
	key  string
	page *Page
}

func (c *remoteCacheClient) flusher() {
	for w := range c.pending {
		c.flushFile(w)
	}
}

func (c *remoteCacheClient) toucher() {
	for key := range c.touchCh {
		loc, err := c.locate(key)
		if err != nil {
			c.pcErrors.WithLabelValues("UNKNOWN", http.MethodHead, utils.ErrLabel(err), "-1").Inc()
			continue
		}
		c.existAt(loc, key, &loadOptions{}) // ensure touching remote
	}
}

func (c *remoteCacheClient) flushFile(w remotePendingFile) {
	posted := c.putCache(w.key, w.page.Data, false)
	c.mu.Lock()
	_, ok := c.pages[w.key]
	delete(c.pages, w.key)
	c.mu.Unlock()
	atomic.AddInt64(&c.totalPages, -int64(cap(w.page.Data)))
	w.page.Release()
	if !ok && posted {
		c.remove(w.key, false)
	}
}

type putCacheOpts struct {
	force       bool
	stage       bool
	replicateTo string // host:port; non-empty asks primary server to stream body to this peer (server-side copy)
}

func (c *remoteCacheClient) putCache(key string, data []byte, force bool) bool {
	loc, err := c.locate(key)
	if err != nil {
		c.pcErrors.WithLabelValues("UNKNOWN", http.MethodPut, utils.ErrLabel(err), "-1").Inc()
		return false
	}

	opts := putCacheOpts{force: force}
	put := func(loc cacheLocation, retries int) (error, int) {
		const (
			backoffBase = time.Second
			backoffMax  = 5 * time.Second
		)

		retried := 0
		err := c.putCacheAt(loc, data, opts)
		// Cache writes are background best-effort; retry transient failures briefly to reduce later cache misses.
		for ; shouldRetryPutCache(err) && retried < retries; retried++ {
			utils.SleepWithJitter(min(backoffBase<<retried, backoffMax))
			err = c.putCacheAt(loc, data, opts)
		}
		return err, retried
	}

	err, retried := put(loc, 3)
	if err == nil {
		return true
	}
	// Primary failed; best-effort to try the secondary as fallback - it's likely about to be promoted.
	if _, loc2, e2 := c.locate2(key); e2 == nil && !loc2.isEmpty() && loc != loc2 {
		logger.Infof("Put primary cache %s on %s failed after %d retries: %v; try secondary %s", key, loc.addr, retried, err, loc2.addr)
		if err2, _ := put(loc2, 0); err2 != nil {
			logger.Warnf("Put cache %s failed: primary %s after %d retries: %v; secondary %s: %v", key, loc.addr, retried, err, loc2.addr, err2)
			return false
		}
		return true
	}
	return false
}

type cacheHTTPError struct {
	statusCode int
	body       string
}

func (e *cacheHTTPError) Error() string {
	return fmt.Sprintf("unexpected status code: %d%s", e.statusCode, e.bodyDetail())
}

func (e *cacheHTTPError) bodyDetail() string {
	if e.body == "" {
		return ""
	}
	return fmt.Sprintf(", body: %s", e.body)
}

func newCacheHTTPError(resp *http.Response) *cacheHTTPError {
	return &cacheHTTPError{
		statusCode: resp.StatusCode,
		body:       responseBodySnippet(resp), // for debugging
	}
}

func responseBodySnippet(resp *http.Response) string {
	const limit = 256

	if resp == nil || resp.Body == nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return strings.ReplaceAll(string(b), "\n", "\\n")
}

func shouldRetryPutCache(err error) bool {
	if isTimeoutErr(err) || isConnRefused(err) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var httpErr *cacheHTTPError
	return errors.As(err, &httpErr) &&
		(httpErr.statusCode == http.StatusRequestTimeout || httpErr.statusCode == http.StatusTooManyRequests)
}

func (c *remoteCacheClient) putCacheAt(loc cacheLocation, data []byte, opts putCacheOpts) error {
	c.inFlightPuts.Add(1)
	defer c.inFlightPuts.Add(-1)
	url := loc.url
	addr := loc.addr

	u, err := neturl.Parse(url)
	if err != nil {
		return err
	}
	query := u.Query()
	if opts.stage {
		query.Set("stage", "true")
	}
	if opts.force {
		query.Set("force", "true")
	}
	if opts.replicateTo != "" {
		query.Set("replicate-to", opts.replicateTo)
	}
	u.RawQuery = query.Encode()
	url = u.String()

	timeo := cacheReadTimeo
	if opts.force {
		timeo = time.Hour // should wait longer for force cache
	} else if opts.stage {
		timeo = 2 * cacheReadTimeo // smaller timeout cause more writes to oss, which is more likely to timeout and may cause InterruptedError to user
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeo)
	defer cancel()
	var contentLength int64
	start := time.Now()
	statusCode := -1
	defer func() {
		if err != nil {
			c.pcErrors.WithLabelValues(addr, http.MethodPut, utils.ErrLabel(err), strconv.Itoa(statusCode)).Inc()
		}
		c.metrics.cacheWriteHist.Observe(time.Since(start).Seconds())
	}()

	var body io.Reader
	if c.config.CacheChecksum != CsNone {
		footer := checksum(data)
		body = io.MultiReader(bytes.NewReader(data), bytes.NewReader(footer))
		contentLength = int64(len(data) + len(footer))
	} else {
		body = bytes.NewReader(data)
		contentLength = int64(len(data))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		return err
	}
	req.ContentLength = contentLength
	if contentLength >= largeIOThreshold { // avoid sending a large body before an overloaded JCache can reject it.
		req.Header.Set("Expect", "100-continue")
	}
	c.metrics.cacheWrites.Add(1)
	c.metrics.cacheWriteBytes.Add(float64(contentLength))
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	statusCode = resp.StatusCode
	defer drainResponse(resp)
	if resp.StatusCode != http.StatusCreated {
		// Keep "unexpected status code: N" as the prefix so utils.ErrLabel
		// (which trims at the first comma) yields the same metric label.
		err = newCacheHTTPError(resp)
		return err
	}
	// Cross-check to ensure server understands this requirement
	if opts.replicateTo != "" {
		if got := resp.Header.Get(replicatedToHdr); got != opts.replicateTo {
			err = fmt.Errorf("server did not confirm replicate-to %q (got %q)", opts.replicateTo, got)
			return err
		}
	}
	return nil
}

func (c *remoteCacheClient) remove(key string, stage bool) {
	c.touched.Delete(key)
	c.mu.Lock()
	delete(c.pages, key) // may or may not exist
	c.mu.Unlock()
	if stage {
		c.removeStagedKey(key)
	}
	loc1, loc2, err := c.locate2(key)
	if err != nil {
		c.pcErrors.WithLabelValues("", http.MethodDelete, utils.ErrLabel(err), "-1").Inc()
		return
	}
	var wg sync.WaitGroup
	if !loc2.isEmpty() && loc1 != loc2 {
		wg.Add(1)
		go func() {
			c.removeAt(key, stage, loc2)
			wg.Done()
		}()
	}
	c.removeAt(key, stage, loc1)
	wg.Wait()
}

func (c *remoteCacheClient) addStagedKey(key string) {
	c.mu.Lock()
	if _, ok := c.stagedKeys[key]; !ok {
		c.stagedKeys[key] = struct{}{}
		c.metrics.stageBlocks.Add(1)
		c.metrics.stageBlockBytes.Add(float64(parseObjOrigSize(key)))
	}
	c.mu.Unlock()
}

func (c *remoteCacheClient) removeStagedKey(key string) {
	c.mu.Lock()
	if _, ok := c.stagedKeys[key]; ok {
		delete(c.stagedKeys, key)
		c.metrics.stageBlocks.Sub(1)
		c.metrics.stageBlockBytes.Sub(float64(parseObjOrigSize(key)))
	}
	c.mu.Unlock()
}

func (c *remoteCacheClient) removeAt(key string, stage bool, loc cacheLocation) {
	url := loc.url
	addr := loc.addr
	if stage {
		u, err := neturl.Parse(url)
		if err != nil {
			c.pcErrors.WithLabelValues(addr, http.MethodDelete, utils.ErrLabel(err), "-1").Inc()
			logger.Warnf("Remove remote cache %s failed: %s", key, err)
			return
		}
		query := u.Query()
		query.Set("stage", strconv.FormatBool(stage))
		u.RawQuery = query.Encode()
		url = u.String()
	}

	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeo)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		c.pcErrors.WithLabelValues(addr, http.MethodDelete, utils.ErrLabel(err), "-1").Inc()
		logger.Warnf("Remove remote cache %s failed: %s", key, err)
		return
	}
	resp, err := c.send(req)
	if err != nil {
		c.pcErrors.WithLabelValues(addr, http.MethodDelete, utils.ErrLabel(err), "-1").Inc()
		if !(isConnRefused(err) || isTimeoutErr(err)) {
			logger.Warnf("Http delete to %s failed: %s", url, err)
		}
		return
	}
	defer drainResponse(resp)
	if resp.StatusCode != http.StatusNoContent {
		httpErr := newCacheHTTPError(resp)
		c.pcErrors.WithLabelValues(addr, http.MethodDelete, resp.Status, strconv.Itoa(resp.StatusCode)).Inc()
		logger.Warnf("Unexpected status code: %d for deleting %s%s", httpErr.statusCode, url, httpErr.bodyDetail())
		return
	}
}

func (c *remoteCacheClient) load(key string, opts ...LoadOpt) (ReadCloser, error) {
	options := &loadOptions{}
	for _, opt := range opts {
		opt(options)
	}
	c.mu.Lock()
	if p, ok := c.pages[key]; ok {
		if options.cacheRoot != nil {
			*options.cacheRoot = "memory_page_remote"
		}
		pr := NewPageReader(p) // acquire refcount within the lock
		c.mu.Unlock()
		return pr, nil
	}
	c.mu.Unlock()
	if options.len == 0 {
		logger.Errorf("Offset and length are required for remote cache read")
		return nil, fmt.Errorf("offset and length are required for remote cache read")
	}
	loc, err := c.locate(key)
	if err != nil {
		c.pcErrors.WithLabelValues("UNKNOWN", http.MethodGet, utils.ErrLabel(err), "-1").Inc()
		return nil, err
	}
	if loc.isEmpty() {
		return nil, os.ErrNotExist
	}
	return c.loadAt(loc, key, options)
}

func (c *remoteCacheClient) loadAt(loc cacheLocation, key string, options *loadOptions) (ReadCloser, error) {
	url := loc.url
	addr := loc.addr
	var err error

	statusCode := -1
	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeo)
	defer func() {
		if cancel != nil {
			cancel()
		}
		if err != nil {
			c.pcErrors.WithLabelValues(addr, http.MethodGet, utils.ErrLabel(err), strconv.Itoa(statusCode)).Inc()
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		logger.Warnf("Load remote cache failed: %s", err)
		return nil, os.ErrNotExist
	}
	blockSize := parseObjOrigSize(key)
	if blockSize == 0 {
		return nil, fmt.Errorf("empty block size for %s", url)
	}
	// Expand request range to csBlock boundaries so server can return corresponding per-chunk CRC footer.
	wireOff, wireEnd, err := alignedRemoteRange(options.off, options.len, blockSize)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", url, err)
	}

	start := time.Now()
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", wireOff, wireEnd-1))

	resp, err := c.send(req)
	if err != nil { // fallback to secondary location if connection refused or timeout, in the hope we will get staging blocks when primary is down
		skipReason := "error not retryable"
		if isConnRefused(err) || isTimeoutErr(err) { // TODO: also retry on 5xx errors?
			_, loc2, e2 := c.locate2(key)
			switch {
			case e2 != nil:
				skipReason = fmt.Sprintf("locate secondary failed: %s", e2)
			case loc2.isEmpty():
				skipReason = "no secondary in a different fault domain"
			case loc == loc2: // avoid stackoverflow
				skipReason = "secondary collapsed to primary"
			default:
				logger.Debugf("Load primary cache failed: %s, will retry secondary: %s", err, loc2.addr)
				return c.loadAt(loc2, key, options)
			}
		}
		logger.Warnf("Load remote cache failed: %s, will not retry secondary: %s", err, skipReason)
		return nil, fmt.Errorf("http get failed: %w", err)
	}
	statusCode = resp.StatusCode

	if resp.StatusCode != http.StatusPartialContent { // ensure server understands range requests
		httpErr := newCacheHTTPError(resp)
		drainResponse(resp)
		if c.provider.RingChangedRecently() { // best effort to avoid EIO, tolerate stage upload delay to an hour
			if _, loc2, e2 := c.locate2(key); e2 == nil && !loc2.isEmpty() && loc != loc2 {
				logger.Debugf("Unexpected status code: %d for loading %s%s, maybe because of ring change, will retry secondary: %s", httpErr.statusCode, url, httpErr.bodyDetail(), loc2.addr)
				return c.loadAt(loc2, key, options)
			}
		}
		logger.Debugf("Unexpected status code: %d for loading %s%s, will not retry secondary", httpErr.statusCode, url, httpErr.bodyDetail())
		return nil, fmt.Errorf("load %s: %w", url, httpErr)
	}
	if cr := resp.Header.Get("Content-Range"); !strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", wireOff)) {
		drainResponse(resp)
		return nil, fmt.Errorf("unexpected content range %q from %s, expect to start with bytes %d", cr, url, wireOff)
	}
	var checksums []byte
	if encoded := resp.Header.Get(crc32cChunksHeader); encoded != "" {
		checksums, err = decodeChunkChecksums(encoded, wireEnd-wireOff)
		if err != nil {
			drainResponse(resp)
			return nil, fmt.Errorf("invalid %s header from %s: %w", crc32cChunksHeader, url, err)
		}
	}
	if options.inStage != nil {
		*options.inStage = resp.Header.Get(inStageHeader) == "true"
	}
	if options.cacheRoot != nil {
		*options.cacheRoot = RemoteCachePrefix
	}
	hf := &httpFile{start: start, resp: resp, host: addr, url: url, off: options.off, len: options.len,
		wireOff: wireOff, wireLen: wireEnd - wireOff, checksums: checksums, pcErrors: c.pcErrors, cancel: cancel}
	cancel = nil // to make defer happy
	c.touched.Put(key, struct{}{})
	return hf, nil
}

func alignedRemoteRange(off, length, blockSize int) (int, int, error) {
	if off < 0 || length <= 0 || off+length > blockSize {
		return 0, 0, fmt.Errorf("invalid range: offset %d, length %d, block size %d", off, length, blockSize)
	}
	start := off / csBlock * csBlock
	end := off + length
	if r := end % csBlock; r != 0 {
		end += csBlock - r
		if end > blockSize {
			end = blockSize
		}
	}
	return start, end, nil
}

func decodeChunkChecksums(encoded string, wireLen int) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	expectedLen := (wireLen + csBlock - 1) / csBlock * crc32.Size
	if len(raw) != expectedLen {
		return nil, fmt.Errorf("decoded length %d, want %d", len(raw), expectedLen)
	}
	return raw, nil
}

func (c *remoteCacheClient) exist(key string, opts ...LoadOpt) (string, bool) {
	options := &loadOptions{}
	for _, opt := range opts {
		opt(options)
	}
	c.mu.Lock()
	if _, ok := c.pages[key]; ok {
		c.mu.Unlock()
		if options.cacheRoot != nil {
			*options.cacheRoot = "memory_page_remote"
		}
		return "memory_page_remote", true
	}
	c.mu.Unlock()
	loc, err := c.locate(key)
	if err != nil {
		c.pcErrors.WithLabelValues("UNKNOWN", http.MethodHead, utils.ErrLabel(err), "-1").Inc()
		return "", false
	}
	return c.existAt(loc, key, options)
}

func (c *remoteCacheClient) existAt(loc cacheLocation, key string, options *loadOptions) (string, bool) {
	url := loc.url
	addr := loc.addr
	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeo)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		c.pcErrors.WithLabelValues(addr, http.MethodHead, utils.ErrLabel(err), "-1").Inc()
		logger.Warnf("Check remote cache %s failed: %s", key, err)
		return "", false
	}
	resp, err := c.send(req)
	if err != nil {
		c.pcErrors.WithLabelValues(addr, http.MethodHead, utils.ErrLabel(err), "-1").Inc()
		retrySecondary := isConnRefused(err) || isTimeoutErr(err) // TODO: also retry on 5xx errors?
		logger.Warnf("Http head to %s failed: %s, will retry secondary: %v", url, err, retrySecondary)
		if retrySecondary {
			if _, loc2, e2 := c.locate2(key); e2 == nil && !loc2.isEmpty() && loc != loc2 {
				return c.existAt(loc2, key, options)
			}
		}
		return "", false
	}
	defer drainResponse(resp)
	if resp.StatusCode != http.StatusOK {
		if c.provider.RingChangedRecently() {
			if _, loc2, e2 := c.locate2(key); e2 == nil && !loc2.isEmpty() && loc != loc2 {
				return c.existAt(loc2, key, options)
			}
		}
		if resp.StatusCode != http.StatusNotFound {
			httpErr := newCacheHTTPError(resp)
			c.pcErrors.WithLabelValues(addr, http.MethodHead, resp.Status, strconv.Itoa(resp.StatusCode)).Inc()
			logger.Warnf("unexpected status code: %d for checking %s%s", httpErr.statusCode, url, httpErr.bodyDetail())
		}
		return "", false
	}

	if options.cacheRoot != nil {
		*options.cacheRoot = RemoteCachePrefix
	}
	return RemoteCachePrefix + "://" + addr + resp.Header.Get(cacheRootHdr), true
}

func (c *remoteCacheClient) touch(key string) {
	if _, ok := c.touched.Get(key); ok {
		logger.Debugf("Skip touching %s again", key)
		return
	}
	select {
	case c.touchCh <- key:
		c.touched.Put(key, struct{}{})
	default: // ok to drop
	}
}

type cacheLocation struct {
	url  string
	addr string
}

func (l cacheLocation) isEmpty() bool {
	return l.url == "" && l.addr == ""
}

func isConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}
	return false
}

// build cacheLocation from host and key
func (c *remoteCacheClient) buildCacheLocation(addr, key string) cacheLocation {
	return cacheLocation{
		url:  fmt.Sprintf("http://%s/%s/%s/%s/%s?volume=%s", addr, cacheUrlPrefix, c.config.UUID, cacheDir, key, c.config.Volume),
		addr: addr,
	}
}

func (c *remoteCacheClient) locate(key string) (cacheLocation, error) {
	if !strings.HasPrefix(key, "chunks/") { // key is full path
		logger.Errorf("Key %s does not start with chunks/", key)
		return cacheLocation{}, fmt.Errorf("invalid key %s", key)
	}
	loc := c.provider.Locate(key)
	if loc == "" {
		logger.Warnf("No remote cache provider for %s", key) // should not happen
		return cacheLocation{}, os.ErrNotExist
	}
	return c.buildCacheLocation(loc, key), nil
}

func (c *remoteCacheClient) locate2(key string) (cacheLocation, cacheLocation, error) {
	if !strings.HasPrefix(key, "chunks/") { // key is full path
		logger.Errorf("Key %s does not start with chunks/", key)
		return cacheLocation{}, cacheLocation{}, fmt.Errorf("invalid key %s", key)
	}
	primary, secondary := c.provider.Locate2(key)
	if primary == "" {
		logger.Warnf("No remote cache provider for %s", key) // should not happen
		return cacheLocation{}, cacheLocation{}, os.ErrNotExist
	}
	loc1 := c.buildCacheLocation(primary, key)
	var loc2 cacheLocation
	if secondary != "" && secondary != primary {
		loc2 = c.buildCacheLocation(secondary, key)
	}
	return loc1, loc2, nil
}

var remoteStageErr = errors.New("remote staging error")

// Donot sleep/backoff retry here, so we can fail fast and upload directly to OSS.
// `tierID` from 1.4 is not supported yet
func (c *remoteCacheClient) stage(key string, data []byte, tierID uint8) (string, error) {
	if c.config.MaxStageWrite != 0 && stagingBlocks.Load() > int64(c.config.MaxStageWrite) {
		logger.Debugf("Too many concurrent staging blocks (%d), drop %s", stagingBlocks.Load(), key)
		return "", fmt.Errorf("%w, current: %d, limit: %d", errStageConcurrency, stagingBlocks.Load(), c.config.MaxStageWrite)
	}
	stagingBlocks.Add(1)
	defer stagingBlocks.Add(-1)

	loc, loc2, err := c.locate2(key)
	if err != nil {
		c.pcErrors.WithLabelValues("UNKNOWN", http.MethodPut, utils.ErrLabel(err), "-1").Inc()
		return "", fmt.Errorf("remote cache for %s", key)
	}
	if loc2.isEmpty() || loc == loc2 {
		return "", fmt.Errorf("no secondary remote cache for %s", key)
	}

	if c.inFlightPuts.Load() >= clientCopyConcurrencyLimit {
		err := c.putCacheAt(loc, data, putCacheOpts{stage: true, replicateTo: loc2.addr})
		if err != nil {
			// Leave partial stages for background cleanup; JCache is likely overloaded, so avoid adding rollback pressure.
			return "", fmt.Errorf("%w, key: %s, tee primary[%s]→secondary[%s]: %v",
				remoteStageErr, key, loc.addr, loc2.addr, err)
		}
		c.metrics.stageWriteBytes.Add(float64(len(data))) // 1x wire egress
	} else {
		var wg sync.WaitGroup
		var err1, err2 error
		wg.Add(1)
		go func() {
			defer wg.Done()
			err1 = c.putCacheAt(loc, data, putCacheOpts{stage: true})
		}()
		err2 = c.putCacheAt(loc2, data, putCacheOpts{stage: true})
		wg.Wait() // must wait secondary here as `data []byte` is from a reusable *Page

		if err1 != nil || err2 != nil {
			// %w keeps remoteStageErr as the root for utils.ErrLabel/RootError stability
			return "", fmt.Errorf("%w, key: %s, primary[%s]: %v, secondary[%s]: %v",
				remoteStageErr, key, loc.addr, err1, loc2.addr, err2)
		}
		c.metrics.stageWriteBytes.Add(2 * float64(len(data))) // 2x wire egress
	}

	c.addStagedKey(key)
	return RemoteCachePrefix, nil
}

func (c *remoteCacheClient) removeStage(key string) error {
	c.removeStagedKey(key)
	loc, loc2, err := c.locate2(key)
	if err != nil {
		c.pcErrors.WithLabelValues("UNKNOWN", http.MethodDelete, utils.ErrLabel(err), "-1").Inc()
		return err
	}
	url := loc.url
	addr := loc.addr

	if !loc2.isEmpty() {
		go c.removeAt(key, true, loc2) // actively remove cache in secondary location to save space
	}

	const jsonData = `{"uploaded": true}`
	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeo)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(jsonData))
	if err != nil {
		c.pcErrors.WithLabelValues(addr, http.MethodPatch, utils.ErrLabel(err), "-1").Inc()
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.send(req)
	if err != nil {
		c.pcErrors.WithLabelValues(addr, http.MethodPatch, utils.ErrLabel(err), "-1").Inc()
		return err
	}
	defer drainResponse(resp)
	if resp.StatusCode != http.StatusNoContent {
		httpErr := newCacheHTTPError(resp)
		c.pcErrors.WithLabelValues(addr, http.MethodPatch, resp.Status, strconv.Itoa(resp.StatusCode)).Inc()
		return fmt.Errorf("unexpected status code: %d for marking %s uploaded%s", httpErr.statusCode, url, httpErr.bodyDetail())
	}
	return nil
}

func (c *remoteCacheClient) uploaded(key string, size int) {
}

func (c *remoteCacheClient) stats() (int64, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(len(c.pages)), atomic.LoadInt64(&c.totalPages)
}

func (c *remoteCacheClient) usedMemory() int64 {
	return atomic.LoadInt64(&c.totalPages)
}

func (c *remoteCacheClient) isEmpty() bool {
	return false
}

func (c *remoteCacheClient) getMetrics() *cacheManagerMetrics {
	return c.metrics
}

type httpFile struct {
	start     time.Time
	host      string
	url       string
	off       int // caller requested range, for verification
	len       int
	wireOff   int // requested range expanded to csBlock boundaries
	wireLen   int
	checksums []byte
	resp      *http.Response
	cancel    context.CancelFunc // call when done to free timer
	pcErrors  *prometheus.CounterVec
}

// Can be called only once
func (f *httpFile) ReadAt(p []byte, off int64) (n int, err error) {
	defer func() {
		drainResponse(f.resp) // to reuse connection
		logger.Debugf("Read %s %d bytes, costs %s, err %v", f.url, len(p), time.Since(f.start), err)
	}()
	if off != int64(f.off) {
		logger.Errorf("Code bug: unexpected offset: %d, expect: %d, url: %s", off, f.off, f.url)
		return 0, fmt.Errorf("unexpected offset: %d, expect: %d", off, f.off)
	}
	if len(p) != f.len {
		logger.Errorf("Code bug: unexpected length: %d, expect: %d, url: %s", len(p), f.len, f.url)
		return 0, fmt.Errorf("unexpected length: %d, expect: %d", len(p), f.len)
	}
	if f.resp.ContentLength != -1 && f.resp.ContentLength != int64(f.wireLen) {
		logger.Warnf("unexpected content length: %d, expect: %d for %s", f.resp.ContentLength, f.wireLen, f.url)
		return 0, fmt.Errorf("unexpected content length: %d, expect: %d", f.resp.ContentLength, f.wireLen)
	}
	head := f.off - f.wireOff
	if len(f.checksums) == 0 { // [unlikely] nothing to verify: discard the head padding, deferred drainResponse eats the tail
		if head > 0 {
			if _, err = io.CopyN(io.Discard, f.resp.Body, int64(head)); err != nil {
				return 0, fmt.Errorf("read data from %s failed: %w", f.url, err)
			}
		}
		if n, err = io.ReadFull(f.resp.Body, p); err != nil {
			return 0, fmt.Errorf("read data from %s failed: %w", f.url, err)
		}
		return n, nil
	}
	tail := f.wireLen - head - f.len
	var scratch *Page
	if head > 0 || tail > 0 {
		scratch = NewOffPage(head + tail) // used to consume crc paddings, so we only copy once
		defer scratch.Release()
	}

	verifier := chunkCRCVerifier{expectedChecksums: f.checksums, startOffset: f.wireOff}

	if head > 0 {
		if _, err = io.ReadFull(f.resp.Body, scratch.Data[:head]); err != nil {
			return 0, fmt.Errorf("read data from %s failed: %w", f.url, err)
		}
		if err = verifier.update(scratch.Data[:head]); err != nil {
			return 0, f.reportChecksumError(err)
		}
	}
	if n, err = io.ReadFull(f.resp.Body, p); err != nil {
		return 0, fmt.Errorf("read data from %s failed: %w", f.url, err)
	}
	if err = verifier.update(p); err != nil {
		return 0, f.reportChecksumError(err)
	}
	if tail > 0 {
		if _, err = io.ReadFull(f.resp.Body, scratch.Data[head:]); err != nil {
			return 0, fmt.Errorf("read data from %s failed: %w", f.url, err)
		}
		if err = verifier.update(scratch.Data[head:]); err != nil {
			return 0, f.reportChecksumError(err)
		}
	}
	if err = verifier.finish(); err != nil {
		return 0, f.reportChecksumError(err)
	}
	return n, nil
}

// chunkCRCVerifier consumes one response range in arbitrary-sized pieces.
// It keeps the CRC state for the current 32 KiB chunk and compares each
// completed chunk with the corresponding big-endian checksum from http header.
type chunkCRCVerifier struct {
	expectedChecksums []byte
	startOffset       int

	chunkIndex   int
	bytesInChunk int
	crc          uint32
}

// update accepts consecutive pieces of the same response body. A piece may
// end in the middle of a chunk; the state is carried into the next call.
func (v *chunkCRCVerifier) update(data []byte) error {
	for len(data) > 0 {
		size := min(len(data), csBlock-v.bytesInChunk)
		v.crc = crc32.Update(v.crc, crc32c, data[:size])
		data = data[size:]
		v.bytesInChunk += size
		if v.bytesInChunk == csBlock {
			if err := v.finishChunk(); err != nil {
				return err
			}
		}
	}
	return nil
}

// finish verifies the final short chunk, if any, and confirms that every
// checksum supplied by the server was consumed.
func (v *chunkCRCVerifier) finish() error {
	if v.bytesInChunk != 0 {
		if err := v.finishChunk(); err != nil {
			return err
		}
	}
	if v.chunkIndex*crc32.Size != len(v.expectedChecksums) {
		return fmt.Errorf("checksum count %d does not match data chunks %d", len(v.expectedChecksums)/crc32.Size, v.chunkIndex)
	}
	return nil
}

func (v *chunkCRCVerifier) finishChunk() error {
	checksumOffset := v.chunkIndex * crc32.Size
	if checksumOffset+crc32.Size > len(v.expectedChecksums) {
		return fmt.Errorf("checksum count %d is less than data chunks %d", len(v.expectedChecksums)/crc32.Size, v.chunkIndex+1)
	}
	expected := binary.BigEndian.Uint32(v.expectedChecksums[checksumOffset:])
	if v.crc != expected {
		return fmt.Errorf("data checksum %d != expect %d at chunk offset %d", v.crc, expected, v.startOffset+v.chunkIndex*csBlock)
	}
	v.chunkIndex++
	v.bytesInChunk = 0
	v.crc = 0
	return nil
}

func (f *httpFile) reportChecksumError(err error) error {
	logger.Warnf("Data checksum mismatch for %s at offset %d-%d: %s", f.url, f.wireOff, f.wireOff+f.wireLen, err)
	f.pcErrors.WithLabelValues(f.host, http.MethodGet, "crc-mismatch", strconv.Itoa(f.resp.StatusCode)).Inc()
	return err
}

func (f *httpFile) Close() error {
	if f.cancel != nil {
		f.cancel()
	}
	return nil
}
