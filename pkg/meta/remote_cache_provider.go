package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/hashring"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/zeebo/xxh3"
)

const (
	peerPrefix             = "p:"
	minTopoRefreshInterval = 2 * time.Minute
	maxPeerVnodes          = 65536 // Cache capacity should not exceed ~804 TiB (to avoid OOM).
)

type RemoteCacheProvider struct {
	sync.RWMutex
	ring       *hashring.HashRing
	ctx        context.Context
	kvClient   tkvClient
	prefix     []byte
	providers  map[string]uint32
	providersG prometheus.Gauge
	lastChange time.Time // last time a node was added or removed; used to widen secondary fallback window

	fingerprint atomic.Value // string
	lastRefresh atomic.Int64 // UnixNano
	refreshing  atomic.Bool
}

func newRemoteCacheProvider(ctx context.Context, kv *kvMeta, cluster string) *RemoteCacheProvider {
	p := &RemoteCacheProvider{
		ring:       hashring.New(), // `groupcache/consistenthash` is too slow to add hundreds of providers with a good balanced distribution, so I have implemented a custom consistent hash ring here
		ctx:        ctx,
		prefix:     []byte(peerPrefix + cluster + ":"),
		providers:  make(map[string]uint32),
		lastChange: time.Now(), // we dont know whether ring changed before our start, set a conservative value here so read always retries secondary.
		providersG: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "remote_cache_providers",
			Help:        "Number of discovered remote cache providers.",
			ConstLabels: prometheus.Labels{"cache_cluster": cluster},
		}),
	}
	if pclient, ok := kv.client.(*prefixClient); ok {
		p.kvClient = pclient.tkvClient
	} else {
		logger.Warnf("Remote cache provider only supports tkv with prefixClient")
		return nil
	}
	p.fingerprint.Store("")
	start := time.Now()
	if err := p.updateProviders(); err != nil {
		return nil
	} else if p.Size() == 0 {
		logger.Warnf("Remote cache provider for is empty, prefix: %q", string(p.prefix))
		return nil
	}
	logger.Infof("Built %d remote cache providers for cluster %s in %s", p.Size(), cluster, time.Since(start))
	go p.refreshProviders()
	return p
}

func (p *RemoteCacheProvider) Size() int {
	p.RLock()
	defer p.RUnlock()
	return len(p.providers)
}

func (p *RemoteCacheProvider) updateProviders() error {
	currentProviders := make(map[string]uint32)
	err := p.kvClient.txn(context.TODO(), func(tx *kvTxn) error {
		tx.scan(p.prefix, nextKey(p.prefix), false, func(k, v []byte) bool {
			provider := string(k[len(p.prefix):])
			if provider == "" {
				logger.Warnf("Got empty provider key")
				return true
			}
			vnodes, err := peerVnodes(v)
			if err != nil {
				logger.Warnf("Ignore remote cache provider %s: %v", provider, err)
				return true
			}
			currentProviders[provider] = vnodes
			return true
		})
		return nil
	}, 0)
	if err != nil {
		logger.Warnf("Scan providers failed, %v", err)
		return err
	}

	// Update a copy-on-write clone outside the lock, so a large weight change won't block lookups.
	p.Lock()
	providers, ring := p.providers, p.ring.Clone()
	p.Unlock()

	changed := false
	for provider, vnodes := range currentProviders {
		prev := providers[provider]
		if prev == vnodes {
			continue
		}
		if prev > 0 { // weight changed, the ring must be rebuilt for this provider
			ring.RemoveNode(provider, prev)
			logger.Warnf("Remote cache provider %s changed weight from %d to %d vnodes", provider, prev, vnodes)
		} else {
			logger.Debugf("Add a new provider %s with %d vnodes, total %d", provider, vnodes, len(currentProviders))
		}
		ring.AddNode(provider, vnodes)
		changed = true
	}
	for provider, vnodes := range providers {
		if _, ok := currentProviders[provider]; !ok {
			ring.RemoveNode(provider, vnodes)
			changed = true
			logger.Debugf("Remove stale provider %s, total %d", provider, len(currentProviders))
		}
	}
	fingerprint := nodesFingerprint(currentProviders)

	p.Lock()
	p.ring, p.providers = ring, currentProviders
	if changed {
		p.lastChange = time.Now()
	}
	p.fingerprint.Store(fingerprint)
	p.Unlock()

	p.providersG.Set(float64(len(currentProviders)))
	return nil
}

// peerVnodes parses a positive vnode count from a peer heartbeat.
func peerVnodes(value []byte) (uint32, error) {
	var hb struct {
		Vnodes uint32 `json:"vn"`
	}
	if err := json.Unmarshal(value, &hb); err != nil {
		return 0, fmt.Errorf("invalid heartbeat %q: %w", value, err)
	}
	// Setting weight to zero means explicitly taking cache node offline.
	if hb.Vnodes == 0 || hb.Vnodes > maxPeerVnodes {
		return 0, fmt.Errorf("invalid heartbeat %q: vn must be between 1 and %d", value, maxPeerVnodes)
	}
	return hb.Vnodes, nil
}

func (p *RemoteCacheProvider) refreshProviders() {
	for {
		if p.ctx.Err() != nil {
			return
		}
		utils.SleepWithJitter(time.Minute * 10)
		p.RefreshIfNeeded("", "timer") // force refresh periodically
	}
}

func (p *RemoteCacheProvider) Locate(block string) string {
	p.RLock()
	defer p.RUnlock()
	return p.ring.Lookup(block)
}

func (p *RemoteCacheProvider) Locate2(block string) (string, string) {
	p.RLock()
	defer p.RUnlock()
	return p.ring.LookupAdjacent2(block)
}

func (p *RemoteCacheProvider) Cluster() string {
	return string(p.prefix[len(peerPrefix) : len(p.prefix)-1])
}

func (p *RemoteCacheProvider) RingChangedRecently() bool {
	p.RLock()
	defer p.RUnlock()

	if p.lastChange.IsZero() {
		return false
	}
	return time.Since(p.lastChange) <= time.Hour
}

func (p *RemoteCacheProvider) RefreshIfNeeded(observedFingerprint string, reason string) {
	currentFingerprint := p.fingerprint.Load().(string)
	if observedFingerprint != "" && observedFingerprint == currentFingerprint {
		return
	}
	if time.Since(time.Unix(0, p.lastRefresh.Load())) < minTopoRefreshInterval {
		return
	}

	if !p.refreshing.CompareAndSwap(false, true) {
		return
	}

	logger.Debugf("Refresh remote cache topology by %s, observed fingerprint %s, current fingerprint %s", reason, observedFingerprint, currentFingerprint)
	go func(observedFingerprint, reason string) {
		defer p.refreshing.Store(false)
		defer p.lastRefresh.Store(time.Now().UnixNano())
		if err := p.updateProviders(); err != nil {
			logger.Warnf("Refresh remote cache providers failed by %s: %v", reason, err)
			return
		}

		updatedFingerprint := p.fingerprint.Load().(string)
		if observedFingerprint != "" && observedFingerprint != updatedFingerprint {
			logger.Warnf("Remote cache topology fingerprint mismatch, observed %s, local %s, size %d, update reason %s", observedFingerprint, updatedFingerprint, p.Size(), reason)
		} else {
			logger.Debugf("Remote cache topology refreshed by %s, updated to fingerprint %s", reason, updatedFingerprint)
		}
	}(observedFingerprint, reason)
}

func nodesFingerprint(nodes map[string]uint32) string {
	hasher := xxh3.New()
	for _, node := range slices.Sorted(maps.Keys(nodes)) {
		_, _ = hasher.WriteString(node)
	}
	return strconv.FormatUint(hasher.Sum64(), 10)
}
