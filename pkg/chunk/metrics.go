/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package chunk

import (
	"github.com/prometheus/client_golang/prometheus"
)

// CacheManager Metrics
type cacheManagerMetrics struct {
	cacheDrops      prometheus.Counter
	cacheWrites     prometheus.Counter
	cacheEvicts     *prometheus.CounterVec
	cacheWriteBytes prometheus.Counter
	cacheWriteHist  prometheus.Histogram
	stageBlocks     prometheus.Gauge
	stageBlockBytes prometheus.Gauge
	stageWriteBytes prometheus.Counter
	cacheUsedRatio  *prometheus.GaugeVec
	cacheReaders    prometheus.Gauge
	cacheLoaders    prometheus.Gauge
}

func newCacheManagerMetrics(reg prometheus.Registerer, cacheRoot string) *cacheManagerMetrics {
	metrics := &cacheManagerMetrics{}
	metrics.initMetrics(cacheRoot)
	metrics.registerMetrics(reg, cacheRoot)
	return metrics
}

func (c *cacheManagerMetrics) registerMetrics(reg prometheus.Registerer, cacheRoot string) {
	if reg != nil {
		reg.MustRegister(c.cacheDrops)
		reg.MustRegister(c.cacheWrites)
		reg.MustRegister(c.cacheEvicts)
		reg.MustRegister(c.cacheWriteHist)
		reg.MustRegister(c.cacheWriteBytes)
		reg.MustRegister(c.stageBlocks)
		reg.MustRegister(c.stageBlockBytes)
		reg.MustRegister(c.stageWriteBytes)
		reg.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "staging_writing_blocks",
			Help: "Number of writing blocks in staging.",
		}, func() float64 {
			return float64(stagingBlocks.Load())
		}))
		reg.MustRegister(c.cacheReaders)
		reg.MustRegister(c.cacheLoaders)
		reg.MustRegister(c.cacheUsedRatio)
	}
}

func (c *cacheManagerMetrics) initMetrics(cacheRoot string) {
	c.cacheDrops = prometheus.NewCounter(prometheus.CounterOpts{
		Name:        "blockcache_drops",
		Help:        "dropped block",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.cacheWrites = prometheus.NewCounter(prometheus.CounterOpts{
		Name:        "blockcache_writes",
		Help:        "written cached block",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.cacheEvicts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "blockcache_evicts",
		Help:        "evicted cache blocks",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	}, []string{"reason"})
	c.cacheWriteBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name:        "blockcache_write_bytes",
		Help:        "write bytes of cached block",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.cacheWriteHist = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:        "blockcache_write_hist_seconds",
		Help:        "write cached block latency distribution",
		Buckets:     prometheus.ExponentialBuckets(0.00001, 2, 24),
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.stageBlocks = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "staging_blocks",
		Help:        "Number of blocks in the staging path.",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.stageBlockBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "staging_block_bytes",
		Help:        "Total bytes of blocks in the staging path.",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.cacheReaders = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "store_readers",
		Help:        "number of storage readers",
		ConstLabels: prometheus.Labels{"storage": "cache", "cache_dir": cacheRoot},
	})
	c.cacheLoaders = prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "store_loaders",
		Help:        "number of storage loaders",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.stageWriteBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name:        "staging_write_bytes",
		Help:        "write bytes of blocks in the staging path.",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	})
	c.cacheUsedRatio = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name:        "cache_used_ratio",
		Help:        "cache used ratio",
		ConstLabels: prometheus.Labels{"cache_dir": cacheRoot},
	}, []string{"metric"})
}
