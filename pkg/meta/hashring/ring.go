package hashring

import (
	"encoding/binary"
	"net"

	"github.com/google/btree"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/twmb/murmur3"
)

const DefaultVnodeCount uint32 = 256 // Same as Cassandra

var logger = utils.GetLogger("juicefs")

// ringItem is an entry in the ring keyed by the 64-bit hash, mapped to a single node.
type ringItem struct {
	hash uint64
	node string
}

func (b *ringItem) Less(than btree.Item) bool {
	return b.hash < than.(*ringItem).hash
}

// HashRing is a consistent hash ring implementation.
// It uses MurmurHash3 for hashing, and each node's weight is the number of vnodes it occupies on the ring.
type HashRing struct {
	tree *btree.BTree
}

// New creates an empty HashRing.
func New() *HashRing {
	return &HashRing{tree: btree.New(8)}
}

// Lookup returns the node responsible for the given key.
func (r *HashRing) Lookup(key string) string {
	digest := r.hashKey64(key)
	var out string
	var ok bool

	seek := &ringItem{hash: digest}
	r.tree.AscendGreaterOrEqual(seek, func(i btree.Item) bool {
		ri := i.(*ringItem)
		out = ri.node
		ok = true
		return false
	})
	if ok {
		return out
	}
	if min := r.tree.Min(); min != nil {
		return min.(*ringItem).node
	}
	return ""
}

// LookupAdjacent2 returns two distinct nodes: the primary and the next different node clockwise.
func (r *HashRing) LookupAdjacent2(key string) (string, string) {
	if r.tree.Len() == 0 {
		return "", ""
	}
	digest := r.hashKey64(key)

	// Find primary
	var first string
	var firstHash uint64
	seek := &ringItem{hash: digest}
	r.tree.AscendGreaterOrEqual(seek, func(i btree.Item) bool {
		ri := i.(*ringItem)
		first = ri.node
		firstHash = ri.hash
		return false
	})
	if first == "" {
		if min := r.tree.Min(); min != nil {
			ri := min.(*ringItem)
			first = ri.node
			firstHash = ri.hash
		} else {
			return "", ""
		}
	}

	// Find next different node clockwise
	second := ""
	firstDomain := r.faultDomain(first)
	start := &ringItem{hash: firstHash}
	r.tree.AscendGreaterOrEqual(start, func(i btree.Item) bool {
		ri := i.(*ringItem)
		if r.faultDomain(ri.node) != firstDomain {
			second = ri.node
			return false
		}
		return true
	})
	if second == "" {
		r.tree.Ascend(func(i btree.Item) bool {
			ri := i.(*ringItem)
			if r.faultDomain(ri.node) != firstDomain {
				second = ri.node
				return false
			}
			return true
		})
	}
	return first, second
}

// AddNode adds a node into the ring, replicating it across the given number of vnodes.
func (r *HashRing) AddNode(node string, vnodes uint32) {
	for i := uint32(0); i < vnodes; i++ {
		h := r.hashNode64(node, i)
		probe := &ringItem{hash: h, node: node}
		if existing := r.tree.Get(probe); existing != nil {
			// Hash collision detected; skip this vnode
			logger.Warnf("hash collision on ring, skip vnode: %d, existing: %s, new: %s", h, existing.(*ringItem).node, node)
			continue
		}
		r.tree.ReplaceOrInsert(probe)
	}
}

// RemoveNode removes all virtual nodes of the given node from the ring.
func (r *HashRing) RemoveNode(node string, vnodes uint32) {
	for i := uint32(0); i < vnodes; i++ {
		h := r.hashNode64(node, i)
		probe := &ringItem{hash: h}
		if existing := r.tree.Get(probe); existing != nil {
			ri := existing.(*ringItem)
			if ri.node == node {
				r.tree.Delete(probe)
			} else {
				// Collision case: this vnode never belonged to 'node'
				logger.Warnf("hash collision on ring while removing, skip vnode: %d, existing: %s, remove: %s", h, ri.node, node)
			}
		}
	}
}

// Clone returns a lazy copy-on-write copy; it mutates r, so callers must hold exclusive access to r.
func (r *HashRing) Clone() *HashRing {
	return &HashRing{tree: r.tree.Clone()}
}

// IsEmpty reports whether the ring has no entries.
func (r *HashRing) IsEmpty() bool {
	return r.tree.Len() == 0
}

func (r *HashRing) hashKey64(key string) uint64 {
	return murmur3.StringSum64(key)
}

func (r *HashRing) hashNode64(node string, vnode uint32) uint64 {
	// node bytes + vnode in little-endian
	b := make([]byte, 0, len(node)+4)
	b = append(b, []byte(node)...)
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], vnode)
	b = append(b, buf[:]...)
	return murmur3.Sum64(b)
}

// faultDomain returns node-level failure domain for remote cache providers.
// TODO: this is tightly coupled to the current provider registration format: "host:port".
func (r *HashRing) faultDomain(node string) string {
	host, _, err := net.SplitHostPort(node)
	if err != nil {
		return node
	}
	return host
}
