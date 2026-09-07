package chunk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
)

type CacheProvider interface {
	PublishProvider(inode meta.Ino)
	GetCacheProvider(inode meta.Ino) (provider string)
	InvalidateProvider(inode meta.Ino, provider string)
	OfflineCacheProvider(inodes ...meta.Ino) syscall.Errno
}

type httpCacheClient struct {
	http     *http.Client
	provider CacheProvider
	config   *Config
	metrics  *cacheManagerMetrics
	pcErrors *prometheus.CounterVec
	pcttfb   *prometheus.HistogramVec
}

func (h *httpCacheClient) cache(key string, p *Page, force, dropCache bool) {
}

func (h *httpCacheClient) remove(key string, staging bool) {
	// TODO: fire delete request when staging is true
}

const PeerCachePrefix = "peer://"

func (h *httpCacheClient) load(key string, opts ...LoadOpt) (ReadCloser, error) {
	options := &loadOptions{}
	for _, opt := range opts {
		opt(options)
	}
	if options.len == 0 {
		logger.Errorf("Offset and length are required for peer cache read")
		return nil, fmt.Errorf("offset and length are required for peer cache read")
	}
	loc := h.locate(key, options)
	if loc == "" {
		return nil, os.ErrNotExist
	}

	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeo)
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	url := fmt.Sprintf("http://%s/%s/%s/%s/%s", loc, cacheUrlPrefix, h.config.UUID, cacheDir, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		logger.Warnf("Load peer cache %s failed: %s", key, err)
		return nil, os.ErrNotExist
	}
	off := options.off
	rangeEnd := strconv.Itoa(options.off + options.len - 1)

	start := time.Now()
	rangeHeader := fmt.Sprintf("bytes=%d-%s", off, rangeEnd)
	req.Header.Set("Range", rangeHeader)

	resp, err := h.http.Do(req)
	if err != nil {
		h.pcttfb.WithLabelValues(loc, http.MethodGet, utils.ErrLabel(err), "-1").Observe(time.Since(start).Seconds())
		if options.inode != 0 {
			blockListProvider := ""
			if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) {
				blockListProvider = loc
			}
			h.provider.InvalidateProvider(options.inode, blockListProvider)
		}
		return nil, fmt.Errorf("http get to %s failed: %w", url, err)
	}
	h.pcttfb.WithLabelValues(loc, http.MethodGet, utils.ErrLabel(nil), strconv.Itoa(resp.StatusCode)).Observe(time.Since(start).Seconds())

	if resp.StatusCode != http.StatusPartialContent { // ensure server understands range requests
		resp.Body.Close()
		if options.inode != 0 && resp.StatusCode == tooManyRequests {
			h.provider.InvalidateProvider(options.inode, loc)
		}
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	if cr := resp.Header.Get("Content-Range"); !strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", off)) {
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected content range: %s, expect to start with bytes %d", cr, off)
	}
	if options.inStage != nil {
		*options.inStage = resp.Header.Get(inStageHeader) == "true"
	}
	if options.cacheRoot != nil {
		*options.cacheRoot = PeerCachePrefix + loc + resp.Header.Get(cacheRootHdr)
	}
	// peer servers return no CRC header, so these reads are not verified
	hf := &httpFile{start: start, resp: resp, host: loc, url: url, off: options.off, len: options.len,
		wireOff: options.off, wireLen: options.len, pcErrors: h.pcErrors, cancel: cancel}
	cancel = nil // to make defer happy
	return hf, nil
}

func (h *httpCacheClient) exist(key string, opts ...LoadOpt) (string, bool) {
	options := &loadOptions{}
	for _, opt := range opts {
		opt(options)
	}
	loc := h.locate(key, options)
	if loc == "" {
		return "", false
	}
	url := fmt.Sprintf("http://%s/%s/%s/%s/%s", loc, cacheUrlPrefix, h.config.UUID, cacheDir, key)
	ctx, cancel := context.WithTimeout(context.Background(), cacheReadTimeo)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		logger.Warnf("Check peer cache %s failed: %s", key, err)
		return "", false
	}
	resp, err := h.http.Do(req)
	if err != nil {
		logger.Warnf("Http head to %s failed: %s", url, err)
		return "", false
	}
	defer resp.Body.Close()
	h.pcErrors.WithLabelValues(loc, http.MethodHead, utils.ErrLabel(err), strconv.Itoa(resp.StatusCode)).Inc()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode != http.StatusNotFound {
			logger.Warnf("unexpected status code: %d for checking %s", resp.StatusCode, url)
		}
		return "", false
	}
	if options.cacheRoot != nil {
		*options.cacheRoot = PeerCachePrefix + loc + resp.Header.Get(cacheRootHdr)
	}
	if options.inStage != nil {
		*options.inStage = resp.Header.Get(inStageHeader) == "true"
	}
	return PeerCachePrefix + loc + resp.Header.Get(cacheRootHdr), true
}

func (h *httpCacheClient) locate(key string, options *loadOptions) string {
	if options.inode == 0 {
		logger.Debugf("No inode for %s", key) // serving http?
		return ""
	}
	return h.provider.GetCacheProvider(options.inode)
}

func (h *httpCacheClient) uploaded(key string, size int) {
}

func (h *httpCacheClient) stage(key string, data []byte, tierID uint8) (string, error) {
	return "", errStageUnsupported
}

func (h *httpCacheClient) removeStage(key string) error {
	return nil
}

func (h *httpCacheClient) stats() (int64, int64) {
	return 0, 0
}

func (h *httpCacheClient) usedMemory() int64 {
	return 0
}

func (h *httpCacheClient) isEmpty() bool {
	return false
}

func (h *httpCacheClient) getMetrics() *cacheManagerMetrics {
	return h.metrics
}

func newPeerCache(provider CacheProvider, config *Config, reg prometheus.Registerer) CacheManager {
	peerCfg := *config
	peerCfg.Writeback = false
	peerCfg.CacheDir = "peer"
	metrics := newCacheManagerMetrics(reg, "peer")
	pcErrors := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "peer_cache_client_detail_hist_seconds_count", // Changed from histogram to counter to reduce cardinality, but kept the original name for metrics and alerts compatibility
		Help: "peer cache client error counter",
	}, []string{"peer", "method", "error", "status"})
	pcttfb := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "peer_cache_client_ttfb_hist_seconds",
		Help:    "peer cache client ttfb latency distribution",
		Buckets: prometheus.ExponentialBuckets(0.0001, 2, 15),
	}, []string{"peer", "method", "error", "status"})
	if reg != nil {
		reg.MustRegister(pcErrors)
		reg.MustRegister(pcttfb)
	}
	return &httpCacheClient{
		http:     object.GetHttpClient(),
		provider: provider,
		config:   &peerCfg,
		metrics:  metrics,
		pcErrors: pcErrors,
		pcttfb:   pcttfb,
	}
}

// To reuse connection, also avoid errors like "dial tcp xxx:5050: connect: cannot assign requested address"
func drainResponse(response *http.Response) {
	if response != nil && response.Body != nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
}
