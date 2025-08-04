package meta

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
)

type SizedCache[K comparable, V any] struct {
	mu    sync.RWMutex
	cache map[K]struct {
		inner    V
		lastUsed time.Time
	}
	capacity int
	expire   time.Duration
	OnDelete func(...K)
}

func NewSizedCache[K comparable, V any](capacity int, expire time.Duration) *SizedCache[K, V] {
	sc := &SizedCache[K, V]{
		cache: make(map[K]struct {
			inner    V
			lastUsed time.Time
		}, 1000), // avoid too much memory
		capacity: capacity,
		expire:   expire,
		OnDelete: func(...K) {},
	}
	go sc.cleanupLoop()
	return sc
}
func (sc *SizedCache[K, V]) Get(key K) (V, bool) {
	sc.mu.RLock()
	item, found := sc.cache[key]
	sc.mu.RUnlock()
	if !found {
		var zero V
		return zero, false
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	item, found = sc.cache[key]
	if !found {
		var zero V
		return zero, false
	}
	item.lastUsed = time.Now()
	sc.cache[key] = item
	return item.inner, true
}
func (sc *SizedCache[K, V]) GetOrInsertBy(key K, fn func() V) V {
	sc.mu.RLock()
	item, found := sc.cache[key]
	sc.mu.RUnlock()
	if found {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		current, ok := sc.cache[key]
		if !ok {
			return item.inner
		}
		item = current
		item.lastUsed = time.Now()
		sc.cache[key] = item
		return item.inner
	}

	value := fn()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	item, found = sc.cache[key]
	if !found {
		sc.putUnsafe(key, value)
		return value
	}
	item.lastUsed = time.Now()
	sc.cache[key] = item
	return item.inner
}
func (sc *SizedCache[K, V]) Put(key K, value V) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.putUnsafe(key, value)
}

// Caller should ensure thread safety
func (sc *SizedCache[K, V]) putUnsafe(key K, value V) {
	if len(sc.cache) >= sc.capacity {
		for k := range sc.cache {
			delete(sc.cache, k)
			sc.mu.Unlock()
			sc.OnDelete(k)
			sc.mu.Lock()
			break
		}
	}
	sc.cache[key] = struct {
		inner    V
		lastUsed time.Time
	}{value, time.Now()}
}
func (sc *SizedCache[K, V]) Visit(visitor func(K, V) bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	for k, v := range sc.cache {
		if !visitor(k, v.inner) {
			break
		}
	}
}
func (sc *SizedCache[K, V]) Delete(key K) {
	sc.mu.Lock()
	delete(sc.cache, key)
	sc.mu.Unlock()
	sc.OnDelete(key)
}

func (sc *SizedCache[K, V]) Size() int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return len(sc.cache)
}
func (sc *SizedCache[K, V]) cleanupLoop() {
	var deleteKeys []K
	for {
		utils.SleepWithJitter(sc.expire)
		now := time.Now()
		deleteKeys = deleteKeys[:0]
		sc.mu.Lock()
		for k, v := range sc.cache {
			if now.Sub(v.lastUsed) > sc.expire {
				delete(sc.cache, k)
				deleteKeys = append(deleteKeys, k)
			}
		}
		sc.mu.Unlock()
		sc.OnDelete(deleteKeys...)
	}
}

var procCache = NewSizedCache[uint32, string](1000, 24*time.Hour)

func ProcOf(pid uint32) (proc string) {
	if runtime.GOOS != "linux" {
		return ""
	}
	proc, found := procCache.Get(pid)
	if found {
		return proc
	}
	defer func() {
		procCache.Put(pid, proc)
	}()
	path := fmt.Sprintf("/proc/%d/cmdline", pid)
	f, err := os.Open(path)
	if err != nil { // from other namespace
		return ""
	}
	defer f.Close()
	buf, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	p := bytes.Index(buf, []byte{0}) // some are separated by null
	if p < 0 {
		p = len(buf)
	}
	if sp := bytes.IndexByte(buf[:p], ' '); sp > 0 { // some are separated by space
		p = sp
	}
	if len(buf[:p]) == 0 { // some are empty
		return ""
	}
	return filepath.Base(string(buf[:p])) // some are full path
}

var fullProcCache = NewSizedCache[uint32, string](1000, 24*time.Hour)

func FullProcOf(pid uint32) (proc string) {
	if runtime.GOOS != "linux" {
		return ""
	}
	proc, found := fullProcCache.Get(pid)
	if found {
		return proc
	}
	defer func() {
		fullProcCache.Put(pid, proc)
	}()
	path := fmt.Sprintf("/proc/%d/cmdline", pid)
	f, err := os.Open(path)
	if err != nil { // from other namespace
		return ""
	}
	defer f.Close()
	buf, _ := io.ReadAll(f)
	buf = bytes.TrimRight(buf, "\x00")
	buf = bytes.ReplaceAll(buf, []byte{0}, []byte(" "))
	if len(buf) > 1024 {
		buf = append(buf[:1021], '.', '.', '.')
	}
	return string(buf)
}

var containerIDCache = NewSizedCache[uint32, string](1000, 24*time.Hour)

func ContainerIDOf(pid uint32) (cid string) {
	if runtime.GOOS != "linux" {
		return ""
	}
	cid, found := containerIDCache.Get(pid)
	if found {
		return cid
	}
	defer func() {
		containerIDCache.Put(pid, cid)
	}()
	path := fmt.Sprintf("/proc/%d/cgroup", pid)
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	return parseContainerID(f)
}
func parseContainerID(r io.Reader) (candidate string) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, "kubepods") {
			continue
		}
		segments := strings.FieldsFunc(line, func(r rune) bool {
			return r == '/' || r == ':'
		})
		if len(segments) == 0 {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(segments[len(segments)-1], "cri-containerd-"), ".scope")
		if len(id) == 64 { // container id is the last non-empty segment
			candidate = id
			break
		}
	}
	if len(candidate) >= 6 {
		candidate = candidate[:6]
	}
	return candidate
}
