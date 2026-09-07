package chunk

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type gpfsMountCache struct {
	CacheManager
	blocksMetric prometheus.Gauge
	bytesMetric  prometheus.Gauge
}

func newGpfsMountCache(config *Config, reg prometheus.Registerer, uploader func(key, path string, force bool) bool) CacheManager {
	if fi, err := os.Stat(config.SharedCache); err != nil || !fi.IsDir() {
		if os.IsNotExist(err) {
			fi, err = os.Stat(filepath.Dir(config.SharedCache)) // ignore UUID part
		}
		if err != nil || !fi.IsDir() {
			logger.Warnf("Shared cache %q is not a directory, err: %v, will ignore", config.SharedCache, err)
			return nil
		}
	}
	cfg := *config
	cfg.IsShared = true
	cfg.CacheDir = config.SharedCache
	cfg.FreeSpace = 0.1
	cfg.CacheSize = config.SharedCacheSize
	cfg.CacheItems = int64(cfg.CacheSize / uint64(cfg.BlockSize/2)) // 52,428,800
	cfg.CacheScanInterval = 24 * time.Hour                          // read ignore index so we don't need an accurate index
	if cfg.Writeback && cfg.MaxStageWrite > 20 {
		cfg.MaxStageWrite = 20 // 20 -> 128GiB
	}
	cacheRoot := filepath.Dir(strings.TrimRight(cfg.CacheDir, "/"))
	blocksMetric := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "blockcache_blocks",
		Help:        "number of cached blocks",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	bytesMetric := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "blockcache_bytes",
		Help:        "number of cached bytes",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	if reg != nil {
		reg.MustRegister(blocksMetric, bytesMetric)
	}
	manager := newCacheManager(&cfg, reg, uploader)
	return gpfsMountCache{
		CacheManager: manager,
		blocksMetric: blocksMetric,
		bytesMetric:  bytesMetric,
	}
}

func (c gpfsMountCache) stats() (int64, int64) { // unimplemented
	cnt, used := c.CacheManager.stats()
	c.blocksMetric.Set(float64(cnt))
	c.bytesMetric.Set(float64(used))
	return cnt, used
}

func (c gpfsMountCache) StageKeys() (string, []map[string]interface{}) {
	return c.CacheManager.(*cacheManager).StageKeys()
}
