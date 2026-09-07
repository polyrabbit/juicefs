package hashring

import (
	"fmt"
	"math"
	"testing"

	"github.com/google/btree"
)

func TestHashRingLookup(t *testing.T) {
	makeRing := func(nodes []string, vnodes uint32) *HashRing {
		r := New()
		for _, n := range nodes {
			r.AddNode(n, vnodes)
		}
		return r
	}

	r := makeRing([]string{"node1", "node2", "node3"}, 3)
	if got := r.Lookup("key1"); got != "node1" {
		t.Fatalf("vnode=3: key1 => got %q; want node1,true", got)
	}
	if got := r.Lookup("key2"); got != "node2" {
		t.Fatalf("vnode=3: key2 => got %q; want node2,true", got)
	}
	if got := r.Lookup("key3"); got != "node2" {
		t.Fatalf("vnode=3: key3 => got %q; want node2,true", got)
	}

	r = makeRing([]string{"node1", "node2", "node3"}, 1)
	if got := r.Lookup("key1"); got != "node1" {
		t.Fatalf("vnode=1: key1 => got %q; want node1,true", got)
	}
	if got := r.Lookup("key2"); got != "node1" {
		t.Fatalf("vnode=1: key2 => got %q; want node1,true", got)
	}
	if got := r.Lookup("key3"); got != "node1" {
		t.Fatalf("vnode=1: key3 => got %q; want node1,true", got)
	}
}

func TestHashRingMixedWeightsSameAsRustImplementation(t *testing.T) {
	// Vectors must match `test_ring_mixed_weights_same_as_go_implementation` in JCache.
	r := New()
	for _, n := range []struct {
		node   string
		vnodes uint32
	}{
		{"node-a:5050", DefaultVnodeCount},
		{"node-b:5050", 512},
		{"node-c:5050", 128},
		{"node-d:5050", 384},
	} {
		r.AddNode(n.node, n.vnodes)
	}

	expected := []string{
		"node-c:5050",
		"node-b:5050",
		"node-d:5050",
		"node-c:5050",
		"node-d:5050",
		"node-d:5050",
		"node-b:5050",
		"node-b:5050",
		"node-a:5050",
		"node-b:5050",
		"node-b:5050",
		"node-c:5050",
	}
	for i, want := range expected {
		key := fmt.Sprintf("chunks/golden-%d", i)
		if got := r.Lookup(key); got != want {
			t.Fatalf("lookup mismatch for %s: got %q, want %q", key, got, want)
		}
	}
}

func TestHashRingLookupAdjacent2SkipsSameFaultDomain(t *testing.T) {
	r := New()
	for _, node := range []string{
		"10.191.20.42:5050",
		"10.191.20.42:5051",
		"10.191.20.43:5050",
		"10.191.20.43:5051",
	} {
		r.AddNode(node, DefaultVnodeCount)
	}

	for i := 0; i < 4096; i++ {
		first, second := r.LookupAdjacent2(fmt.Sprintf("key-%d", i))
		if first == "" || second == "" {
			t.Fatalf("LookupAdjacent2 returned empty node: first=%q second=%q", first, second)
		}
		if r.faultDomain(first) == r.faultDomain(second) {
			t.Fatalf("LookupAdjacent2 returned nodes in the same fault domain: first=%q second=%q", first, second)
		}
	}
}

func TestHashRingLookupAdjacent2ReturnsEmptySecondaryWithoutAnotherFaultDomain(t *testing.T) {
	r := New()
	r.AddNode("10.191.20.42:5050", DefaultVnodeCount)
	r.AddNode("10.191.20.42:5051", DefaultVnodeCount)

	first, second := r.LookupAdjacent2("key")
	if first == "" {
		t.Fatal("LookupAdjacent2 returned empty primary")
	}
	if second != "" {
		t.Fatalf("LookupAdjacent2 returned secondary in the same fault domain: first=%q second=%q", first, second)
	}
}

func TestHashRingDistributionThousandNodes(t *testing.T) {
	r := New()
	const numNodes = 1000
	nodes := make([]string, 0, numNodes)
	for i := 1; i <= numNodes; i++ {
		node := fmt.Sprintf("gpu-h800-%04d.host.platform.shaipower.com:5050", i)
		nodes = append(nodes, node)
		r.AddNode(node, DefaultVnodeCount)
	}
	if r.IsEmpty() {
		t.Fatal("ring should not be empty")
	}

	coverage := make(map[string]uint64, numNodes)
	for _, n := range nodes {
		coverage[n] = 0
	}

	first := true
	var firstHash uint64
	var prevHash uint64
	var prevNode string
	r.tree.Ascend(func(i btree.Item) bool {
		ri := i.(*ringItem)
		if first {
			first = false
			firstHash = ri.hash
			prevHash = ri.hash
			prevNode = ri.node
			return true
		}
		delta := ri.hash - prevHash
		coverage[prevNode] += delta
		prevHash = ri.hash
		prevNode = ri.node
		return true
	})
	if first {
		t.Fatal("ring traversal failed")
	}
	wrap := firstHash - prevHash
	coverage[prevNode] += wrap

	var minCov = ^uint64(0)
	var maxCov uint64
	for _, v := range coverage {
		if v < minCov {
			minCov = v
		}
		if v > maxCov {
			maxCov = v
		}
	}
	if minCov == 0 {
		t.Fatalf("min coverage is zero; distribution collapsed: max=%d", maxCov)
	}

	ratio := float64(maxCov) / float64(minCov)
	totalSpace := math.Exp2(64)
	minPct := 100 * float64(minCov) / totalSpace
	maxPct := 100 * float64(maxCov) / totalSpace
	meanPct := 100 * (totalSpace / float64(numNodes)) / totalSpace
	ratioThreshold := 2.0

	t.Logf("nodes=%d vnodes=%d: min=%.6f%% max=%.6f%% mean=%.6f%% ratio=%.4f",
		numNodes, DefaultVnodeCount, minPct, maxPct, meanPct, ratio)
	if ratio > ratioThreshold {
		t.Fatalf("distribution not balanced enough: ratio=%.4f threshold=%.2f", ratio, ratioThreshold)
	}
}

var benchSink string
var benchSink2 string

func BenchmarkHashRingLookup_ThousandNodes(b *testing.B) {
	r := New()
	const numNodes = 1000
	for i := 1; i <= numNodes; i++ {
		r.AddNode(fmt.Sprintf("gpu-h800-%04d.host.platform.shaipower.com:5050", i), DefaultVnodeCount)
	}
	if r.IsEmpty() {
		b.Fatal("ring should not be empty")
	}
	const numKeys = 4096
	keys := make([]string, numKeys)
	for i := 0; i < numKeys; i++ {
		keys[i] = fmt.Sprintf("key-%d", i)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSink = r.Lookup(keys[i%numKeys])
	}
}

func BenchmarkHashRingLookupAdjacent2_ThousandNodes(b *testing.B) {
	r := New()
	const numNodes = 1000
	for i := 1; i <= numNodes; i++ {
		r.AddNode(fmt.Sprintf("gpu-h800-%04d.host.platform.shaipower.com:5050", i), DefaultVnodeCount)
	}
	if r.IsEmpty() {
		b.Fatal("ring should not be empty")
	}
	const numKeys = 4096
	keys := make([]string, numKeys)
	for i := 0; i < numKeys; i++ {
		keys[i] = fmt.Sprintf("key-%d", i)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p, s := r.LookupAdjacent2(keys[i%numKeys])
		benchSink, benchSink2 = p, s
	}
}
