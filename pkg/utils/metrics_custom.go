package utils

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"

	probing "github.com/prometheus-community/pro-bing"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/procfs"
)

var (
	pingBucket      = prometheus.ExponentialBuckets(50, 1.7, 20)
	PingLatencyHist = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "ping_latency_usec",
		Help:    "Ping latency in microseconds",
		Buckets: pingBucket,
	}, []string{"target", "role"})
	TcpOutSegs = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tcp_out_segments_total",
		Help: "TCP out segments",
	})
	TcpRetransSegs = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tcp_retransmitted_segments_total",
		Help: "TCP retransmitted segments",
	})
	psi = prometheus.NewGaugeVec(prometheus.GaugeOpts{ // a gauge, but used as a counter, see: https://github.com/prometheus/node_exporter/issues/1174
		Name: "node_pressure_waiting_seconds_total",
		Help: "Total time in seconds that processes have waited for CPU/Memory/IO",
	}, []string{"resource"})
	pinging    sync.Map
	privileged = os.Getuid() == 0 // less packet loss on privileged mode(?)
	switchMu   sync.Mutex
	EnablePing = false
)

func init() {
	go func() {
		lastScrape := time.Now()
		var lastCpuUsage float64
		for {
			time.Sleep(30 * time.Second)
			ru := GetRusage()
			currentUsage := ru.GetStime() + ru.GetUtime()
			usageDelta := currentUsage - lastCpuUsage

			cpuTimeLimit := time.Since(lastScrape).Seconds() * float64(runtime.GOMAXPROCS(0)) // automaxprocs should have been called
			lastCpuUsage = currentUsage
			lastScrape = time.Now()
			if cpuTimeLimit != 0 && usageDelta/cpuTimeLimit > 0.9 {
				logger.Warnf("CPU usage is too high: %.2f%%, cores: %d", usageDelta/cpuTimeLimit*100, runtime.GOMAXPROCS(0))
			}
		}
	}()
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		logger.Warnf("Failed to get default procfs: %v", err)
		return
	}
	go func() {
		proc, err := fs.Self()
		if err != nil {
			logger.Warnf("Failed to get self proc: %v", err)
			return
		}
		for {
			if snmpProc, err := proc.Snmp(); err != nil {
				logger.Warnf("Failed to get SNMP data: %v", err)
			} else {
				if out := snmpProc.Tcp.OutSegs; out != nil {
					TcpOutSegs.Set(*out)
				}
				if retran := snmpProc.Tcp.RetransSegs; retran != nil {
					TcpRetransSegs.Set(*retran)
				}
			}
			time.Sleep(time.Minute)
		}
	}()
	go func() {
		for {
			for _, resource := range []string{"cpu", "memory", "io"} {
				if psiStats, err := fs.PSIStatsForResource(resource); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						logger.Warnf("PSI is not available on this kernel, stop PSI collector")
						return
					}
					logger.Warnf("Failed to get PSI stats for %s: %v", resource, err)
				} else {
					if psiStats.Some == nil {
						logger.Warnf("PSI stats for %s has no some data", resource)
						continue
					}
					psi.WithLabelValues(resource).Set(float64(psiStats.Some.Total) / 1000.0 / 1000.0)
					if psiStats.Some.Avg10 > 95 {
						logger.Warnf("High %s pressure: %.2f%%", resource, psiStats.Some.Avg10)
					}
				}
			}
			time.Sleep(time.Minute)
		}
	}()
}

func RegisterMetrics(registerer prometheus.Registerer) {
	registerer.MustRegister(PingLatencyHist)
	registerer.MustRegister(TcpOutSegs)
	registerer.MustRegister(TcpRetransSegs)
	registerer.MustRegister(psi)
	if runtime.GOOS == "linux" {
		fs, err := procfs.NewDefaultFS()
		if err != nil {
			logger.Warnf("Initialize process scheduler metrics: %v", err)
			return
		}
		registerer.MustRegister(&schedCollector{
			fs:       fs,
			previous: make(map[int]schedSample),
			waitDesc: prometheus.NewDesc("process_sched_run_delay_seconds_total",
				"Observed total time in seconds that JuiceFS threads have waited on a CPU run queue.", nil, nil),
			timeslicesDesc: prometheus.NewDesc("process_sched_timeslices_total",
				"Observed total number of times JuiceFS threads have been scheduled onto a CPU.", nil, nil),
		})
	}
}

type schedSample struct {
	start, wait, timeslices uint64
}

type schedCollector struct {
	fs                       procfs.FS
	mu                       sync.Mutex
	previous                 map[int]schedSample
	waitDesc, timeslicesDesc *prometheus.Desc
	totalWait                float64
	totalTimeslices          uint64
}

func (c *schedCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.waitDesc
	ch <- c.timeslicesDesc
}

func (c *schedCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	threads, err := c.fs.AllThreads(os.Getpid())
	if err != nil {
		logger.Warnf("Collect process scheduler metrics: %v", err)
		return
	}
	next := make(map[int]schedSample, len(threads))
	var waitDelta, timeslicesDelta uint64
	for _, thread := range threads {
		stat, err := thread.Stat()
		var sched procfs.ProcSchedstat
		if err == nil {
			sched, err = thread.Schedstat()
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			logger.Warnf("Collect scheduler metrics for thread %d: %v", thread.PID, err)
			return
		}
		current := schedSample{start: stat.Starttime, wait: sched.WaitingNanoseconds, timeslices: sched.RunTimeslices}
		wait, timeslices := current.wait, current.timeslices
		if old, ok := c.previous[thread.PID]; ok && old.start == current.start { // use start times to distinguish reused TIDs
			if current.wait >= old.wait {
				wait -= old.wait
			}
			if current.timeslices >= old.timeslices {
				timeslices -= old.timeslices
			}
		}
		waitDelta += wait
		timeslicesDelta += timeslices
		next[thread.PID] = current
	}
	// Keep observed deltas when threads exit
	c.totalWait += float64(waitDelta) / 1e9
	c.totalTimeslices += timeslicesDelta
	c.previous = next
	ch <- prometheus.MustNewConstMetric(c.waitDesc, prometheus.CounterValue, c.totalWait)
	ch <- prometheus.MustNewConstMetric(c.timeslicesDesc, prometheus.CounterValue, float64(c.totalTimeslices))
}

func BatchStartPing(endpoints []string, role string) {
	for _, endpoint := range endpoints {
		StartPing(endpoint, role)
	}
}

func BatchStopPing(endpoints []string) {
	for _, endpoint := range endpoints {
		StopPing(endpoint)
	}
}

func StartPing(host, role string) {
	if !EnablePing {
		return
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if _, ok := pinging.Load(host); ok {
		logger.Debugf("Ping %s is already in progress", host)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	pinging.Store(host, cancel)

	go func() {
		defer pinging.Delete(host)
		for {
			time.Sleep(30 * time.Second)
			start := time.Now()
			pinger := probing.New(host)
			pinger.Count = 1
			pinger.Timeout = 5 * time.Second
			pinger.ResolveTimeout = 5 * time.Second
			pinger.SetPrivileged(privileged)
			err := pinger.RunWithContext(ctx)
			if err != nil {
				// if err is context cancelled
				if ctx.Err() != nil {
					return
				}
				switchMu.Lock() // less warning log
				// if err is operation not permitted, try privileged mode
				if (errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)) && pinger.Privileged() == privileged {
					logger.Warnf("Failed to ping %s: %s, role: %s, will switch privileged mode to %v", host, err, role, !privileged)
					privileged = !privileged
					switchMu.Unlock()
					continue
				}
				switchMu.Unlock()
				logger.Warnf("Failed to ping %s: %s, role: %s, privileged: %v", host, err, role, pinger.Privileged())
				PingLatencyHist.WithLabelValues(host, role).Observe(float64(pinger.Timeout.Microseconds()))
			} else {
				// If the packet loss is 100, it means that the packet didn't reach the host
				stats := pinger.Statistics()
				if stats.PacketLoss == 100 {
					logger.Warnf("Packet loss is 100%%, target %s, role: %s, packet sent %d, cost: %s", host, role, stats.PacketsSent, time.Since(start))
					PingLatencyHist.WithLabelValues(host, role).Observe(float64(pinger.Timeout.Microseconds()))
				} else {
					PingLatencyHist.WithLabelValues(host, role).Observe(float64(stats.AvgRtt.Microseconds()))
				}
			}
		}
	}()
}

func StopPing(host string) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if cancel, ok := pinging.Load(host); !ok {
		logger.Debugf("Ping %s is already canceled", host)
		return
	} else {
		cancel.(context.CancelFunc)()
		pinging.Delete(host)
		logger.Debugf("Stop ping %s", host)
	}
}
