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

package vfs

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	opsDurationsHistogram = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "fuse_ops_durations_histogram_seconds",
		Help:    "Operations latency distributions.",
		Buckets: prometheus.ExponentialBuckets(0.00001, 1.8, 29), // should cover range of `objectReqsHistogram`
	}, []string{"method"})
	opsIOErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fuse_ops_io_errors",
		Help: "Number of IO errors.",
	}, []string{"method", "errno"})
)

type logReader struct {
	sync.Mutex
	buffer chan []byte
	last   []byte
}

var (
	readerLock sync.RWMutex
	readers    map[uint64]*logReader
)

func init() {
	readers = make(map[uint64]*logReader)
}

func slowLogThreshold(method string) time.Duration {
	switch method {
	case "lookup", "getattr", "access", "open", "opendir",
		"mknod", "rmdir", "symlink", "readlink", "link", "create", "setattr",
		"setxattr", "getxattr", "listxattr", "removexattr", "statfs", "ioctl", "chflags":
		return time.Second // align with SlowIO threshold in dataloader
	default:
		return time.Second * 10
	}
}

func logit(ctx Context, method string, err syscall.Errno, format string, args ...interface{}) {
	used := ctx.Duration()
	opsDurationsHistogram.WithLabelValues(method).Observe(used.Seconds())
	if err != 0 {
		opsIOErrors.WithLabelValues(method, utils.ErrnoName(err)).Inc()
	}
	slowThreshold := slowLogThreshold(method)
	needsLog := !(err == 0 || err == syscall.ENOENT || err == syscall.ENOTEMPTY || err == syscall.EWOULDBLOCK) || used >= slowThreshold
	readerLock.RLock()
	defer readerLock.RUnlock()
	if len(readers) == 0 && !needsLog {
		return
	}
	for i, a := range args {
		switch v := a.(type) {
		case string:
			if !strconv.CanBackquote(v) {
				args[i] = strings.Trim(strconv.Quote(v), "\"")
			}
		}
	}
	cmd := fmt.Sprintf(method+" "+format, args...)
	t := utils.Now()
	ts := t.Format("2006.01.02 15:04:05.000000")
	if needsLog {
		if procCli := meta.FullProcOf(ctx.Pid()); len(procCli) > 0 { // no proc name in [] if we already printed full cli
			cmd += " | " + procCli
		}
	} else if procName := meta.ProcOf(ctx.Pid()); procName != "" {
		cmd += " | " + procName
	}
	slow := ""
	if used >= slowThreshold {
		slow = "[SLOW!] "
	}
	cmd += fmt.Sprintf(" | %s%s <%.6f>", slow, strerr(err), used.Seconds()) // keep latency last field so `profile` command can parse it.
	container := ""
	if cid := meta.ContainerIDOf(ctx.Pid()); cid != "" {
		container = fmt.Sprintf(",cid:%s", cid)
	}
	line := fmt.Sprintf("[uid:%d,gid:%d,pid:%d%s] %s", ctx.Uid(), ctx.Gid(), ctx.Pid(), container, cmd)

	if needsLog {
		logger.Infoln(line)
	}
	for _, r := range readers {
		select {
		case r.buffer <- []byte(fmt.Sprintf("%s %s\n", ts, line)):
		default:
		}
	}
}

func openAccessLog(fh uint64) uint64 {
	readerLock.Lock()
	defer readerLock.Unlock()
	readers[fh] = &logReader{buffer: make(chan []byte, 10240)}
	return fh
}

func closeAccessLog(fh uint64) {
	readerLock.Lock()
	defer readerLock.Unlock()
	delete(readers, fh)
}

func readAccessLog(fh uint64, buf []byte) int {
	readerLock.RLock()
	r, ok := readers[fh]
	readerLock.RUnlock()
	if !ok {
		return 0
	}
	r.Lock()
	defer r.Unlock()
	var n int
	if len(r.last) > 0 {
		n = copy(buf, r.last)
		r.last = r.last[n:]
	}
	var t = time.NewTimer(time.Second)
	defer t.Stop()
	for n < len(buf) {
		select {
		case line := <-r.buffer:
			l := copy(buf[n:], line)
			n += l
			if l < len(line) {
				r.last = line[l:]
			}
		case <-t.C:
			if n == 0 {
				n = copy(buf, "#\n")
			}
			return n
		}
	}
	return n
}
