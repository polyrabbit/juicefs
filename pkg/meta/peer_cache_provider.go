package meta

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"slices"
	"syscall"
	"time"
)

type cacheProvider struct {
	sid  uint64
	host string
}

func (m *baseMeta) GetCacheProvider(inode Ino) (provider string) {
	return "" // TODO: implement for other meta engines
}

const keyCacheProvider = "D" // increase every time when cache format changes

func (m *kvMeta) GetCacheProvider(inode Ino) (provider string) {
	var sid uint64
	if p, cached := m.of.inodeProvider.Get(inode); cached {
		if _, blocked := m.of.sidBlocklist.Get(p.sid); !blocked {
			return p.host
		}
	}
	if _, isNeg := m.of.inodeNoProvider.Get(inode); isNeg {
		return ""
	}
	provider, sid = m.GetCacheProviderUncached(inode)
	if sid == m.sid {
		provider = "" // local cache should have been checked, avoid peer cache reading again
	}
	if _, blocked := m.of.sidBlocklist.Get(sid); blocked {
		provider = ""
	}
	if provider == "" {
		m.of.inodeNoProvider.Put(inode, struct{}{})
	} else {
		m.of.inodeProvider.Put(inode, cacheProvider{sid: sid, host: provider})
	}
	logger.Debugf("Get cache provider for %d: %q", inode, provider)
	return provider
}

type GetCacheProviderUncached interface {
	GetCacheProviderUncached(inode Ino) (provider string, sid uint64)
}

var _ GetCacheProviderUncached = new(kvMeta)

// Used by `info` cmd, should also return self for debuging purpose.
func (m *kvMeta) GetCacheProviderUncached(inode Ino) (provider string, sid uint64) {
	var sidb []byte
	if e := m.GetXattr(Background().WithValue(txMethodKey{}, "getCacheProvider"), m.checkRoot(inode), keyCacheProvider, &sidb); e != 0 {
		if e != ENOATTR {
			logger.Warnf("Get cache provider for %d: %s", inode, e)
		} else {
			logger.Debugf("No cache provider tag for %d", inode)
		}
		return
	}
	if len(sidb) < 8 {
		logger.Warnf("Invalid cache provider tag for %d: %x", inode, sidb)
		return
	}
	sid = binary.BigEndian.Uint64(sidb)
	provider = m.addrOfSid(sid)
	return
}

func (m *kvMeta) addrOfSid(sid uint64) (addr string) {
	addr, found := m.of.sidAddrCache.Get(sid)
	if found {
		return addr
	}
	defer func() {
		m.of.sidAddrCache.Put(sid, addr)
		if sid != 0 && addr == "" {
			m.of.sidBlocklist.Put(sid, struct{}{}) // sid is down, block it for future query
		}
		logger.Debugf("Host of %d: %s", sid, addr)
	}()
	if sess, err := m.getSession(sid, false); err != nil {
		logger.Warnf("Get session %d: %s", sid, err)
		return ""
	} else if sess != nil && sess.CachePort != "" && sess.HostName != "" {
		return sess.HostName + ":" + sess.CachePort
	} else {
		logger.Debugf("Session %d not found", sid)
		return ""
	}
}

func (m *baseMeta) PublishProvider(inode Ino) {
	if m.conf.ReadOnly {
		logger.Debugf("Read-only mode, no sid for current session")
		return
	}
	if CachePort == "" {
		logger.Warnf("Cache port not set? won't act as a cache provider")
		return
	}
	if _, ok := m.of.updatingCacheTag.Get(inode); ok {
		logger.Debugf("Cache host for %d already published recently", inode)
		return
	}
	select {
	case m.of.cacheHostCh <- inode:
		m.of.updatingCacheTag.Put(inode, struct{}{})
	default:
		m.publishDrops.Add(1)
	}
}

func (m *kvMeta) flushCacheProvider(ctx Context) {
	if m.sid == 0 {
		logger.Debugf("No sid for current session, cannot flush cache provider")
		return
	}
	m.sessWG.Add(1)
	buf := make([]byte, 0, 8)
	buf = binary.BigEndian.AppendUint64(buf, m.sid)
	go func() {
		defer m.sessWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case ino := <-m.of.cacheHostCh:
				batch := []Ino{ino}
				for len(batch) < 100 { // batch tagging
					select {
					case ino = <-m.of.cacheHostCh:
						batch = append(batch, ino)
					default:
						goto tagging
					}
				}
			tagging:
				m.publishBatch.Observe(float64(len(batch)))
				var retried int
				if eno := m.tagCacheProvider(batch, buf, &retried); eno != 0 {
					logger.Warnf("Set cache host for %v: %s", batch, eno)
				}
				if retried > 0 { // had a conflict, next files are likely to conflict as well. Add a long delay for them.
					time.Sleep(time.Millisecond * time.Duration(retried*rand.Int()%1000))
				}
			}
		}
	}()
}

func (m *kvMeta) tagCacheProvider(inodes []Ino, self []byte, retried *int) syscall.Errno {
	if len(self) < 8 {
		logger.Warnf("Invalid cache provider tag for %x", self)
		return syscall.EINVAL
	}
	keys := make([][]byte, len(inodes))
	for i, inode := range inodes {
		keys[i] = m.xattrKey(inode, keyCacheProvider)
	}
	newSid := binary.BigEndian.Uint64(self)
	return errno(m.txn(Background(), func(tx *kvTxn) error {
		if retried != nil {
			*retried = tx.retry
		}
		if tx.retry > 0 {
			return nil
		}
		values := tx.gets(keys...)
		for i, v := range values {
			if bytes.Equal(v, self) { // maybe from warmup
				m.of.providing.Put(inodes[i], struct{}{})
				continue
			}
			if len(v) >= 8 {
				oldSid := binary.BigEndian.Uint64(v)
				// newTs := binary.BigEndian.Uint64(self[8:])
				// var oldTs uint64
				// if len(v) >= 16 { // old version doesnot have timestamp
				// 	oldTs = binary.BigEndian.Uint64(v[8:])
				// }
				// if tx.retry > 0 {
				// 	if int64(newTs-oldTs) > 3600 {
				// 		logger.Warnf("Conflict happend %d, newTs=%d, oldTs=%d, why no one updated inode %d?", tx.retry, newTs, oldTs, inode)
				// 	}
				// }
				// if uint64(time.Now().Unix())-newTs > 10 {
				// 	logger.Warnf("Unexpected large gap %d", uint64(time.Now().Unix())-newTs)
				// }
				_, stillCached := m.of.inodeProvider.Get(inodes[i]) // prior probe marks current provider doesnot cache the inode any more
				// if !blocked && int64(newTs-oldTs) <= 3600 { // no bounce within 1h, also distribute the load
				// 	logger.Debugf("Ignore cache provider change %d %d -> %d, last updated in %ds", inode, oldSid, newSid, newTs-oldTs)
				// 	return nil
				// }
				// Delay overwriting provider unless absolutely necessary, for the following casese:
				// 1. In most cases, workers of the same job have the same lifecycle, so there is no scenario that requires inheriting the provider role. Election can be performed on demand.
				// 2. Some users warmup data on NVMe and read from SATA, hoping to use the NVMe disk cache as much as possible. Moreover, NVMe disks are larger. If the provider role is inherited by a SATA disk, but this SATA disk soon triggers eviction, it will lead to a lower cache hit rate later. In this case, it would be better not to support the provider inheritance feature and let a stable instance serve as the provider.
				// 3. If a smaller instance is used as the provider, when its key is evicted, a larger instance will know (by deleting inodeProvider cache) and thus have more chances to become the provider.
				if stillCached && m.sessionAlive(tx, oldSid) {
					logger.Debugf("Ignore cache provider change %d %d -> %d, old session is still alive", inodes[i], oldSid, newSid)
					continue
				}
			}
			m.of.providing.Put(inodes[i], struct{}{})
			logger.Debugf("Tag cache provider as %x for %d", self, inodes[i])
			tx.set(keys[i], self)
		}
		return nil
	}))
}

func (m *kvMeta) sessionAlive(tx *kvTxn, sid uint64) bool {
	if sid == 0 {
		return false
	}
	if _, blocked := m.of.sidBlocklist.Get(sid); blocked {
		return false
	}
	if _, aliveInCache := m.of.sidAliveCache.Get(sid); aliveInCache {
		return true
	}
	aliveInMeta := tx.exist(m.sessionKey(sid))
	if !aliveInMeta {
		m.of.sidBlocklist.Put(sid, struct{}{})
	} else {
		m.of.sidAliveCache.Put(sid, struct{}{})
	}
	return aliveInMeta
}

func (m *baseMeta) InvalidateProvider(inode Ino, provider string) { // actually invalidate sid
	if inode == 0 {
		logger.Errorf("Got an empty inode, should not happen!")
		return
	}
	var targetSid uint64
	if provider != "" {
		m.of.sidAddrCache.Visit(func(sid uint64, addr string) bool {
			if addr == provider {
				targetSid = sid
				return false
			}
			return true
		})
	}
	if targetSid != 0 {
		m.of.sidBlocklist.Put(targetSid, struct{}{})
		m.of.sidAddrCache.Delete(targetSid)
	}
	m.of.inodeProvider.Delete(inode)
	m.of.updatingCacheTag.Delete(inode)
	logger.Debugf("Invalidate cache provider for %d: %d(addr=%q)", inode, targetSid, provider)
}

func (m *baseMeta) OfflineCacheProvider(inodes ...Ino) syscall.Errno {
	if kv, ok := m.en.(*kvMeta); ok && m.sid > 0 {
		return kv.offlineCacheProvider(inodes...)
	}
	return syscall.ENOTSUP
}

func (m *kvMeta) offlineCacheProvider(inodes ...Ino) syscall.Errno {
	if len(inodes) == 0 {
		return 0
	}
	if m.sid == 0 {
		logger.Warnf("No sid for current session, cannot offline cache provider")
		return syscall.EINVAL
	}
	start := time.Now()
	var deleted int64
	for chunks := range slices.Chunk(inodes, 1000) { // ~16ms per 1000
		if err := errno(m.txn(Background(), func(tx *kvTxn) error {
			keys := make([][]byte, len(chunks))
			for i, inode := range chunks {
				keys[i] = m.xattrKey(inode, keyCacheProvider)
				m.of.inodeProvider.Delete(chunks[i])
				m.of.inodeNoProvider.Delete(chunks[i])
				m.of.updatingCacheTag.Delete(chunks[i])
				m.of.providing.Delete(chunks[i])
			}
			for i, value := range tx.gets(keys...) {
				if value == nil {
					continue
				}
				if len(value) >= 8 {
					existingSid := binary.BigEndian.Uint64(value)
					if existingSid != m.sid {
						continue
					}
				}
				logger.Debugf("Offline cache provider(sid: %d) for %d", m.sid, chunks[i])
				tx.delete(keys[i])
				deleted += 1
			}
			return nil
		})); err != 0 {
			return err
		}
	}
	logger.Infof("Offline %d/%d cache providers costs %v", deleted, len(inodes), time.Since(start))
	return 0
}
