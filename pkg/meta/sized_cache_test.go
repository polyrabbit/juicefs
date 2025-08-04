package meta

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseContainerID(t *testing.T) {
	type args struct {
		r io.Reader
	}
	tests := []struct {
		name string
		args args
		want string
	}{{
		name: "empty",
		args: args{r: strings.NewReader(`12:freezer:/
11:rdma:/
10:blkio:/init.scope
9:devices:/init.scope
8:perf_event:/
7:cpu,cpuacct:/init.scope
6:memory:/init.scope
5:hugetlb:/
4:cpuset:/
3:net_cls,net_prio:/
2:pids:/init.scope
1:name=systemd:/init.scope
0::/init.scope`)},
		want: "",
	}, {
		name: "containerd",
		args: args{r: strings.NewReader(`12:freezer:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
11:blkio:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
10:devices:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
9:pids:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
8:cpu,cpuacct:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
7:perf_event:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
6:rdma:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
5:cpuset:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
4:net_cls,net_prio:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
3:hugetlb:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
2:memory:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
1:name=systemd:/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917
0::/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917`)},
		want: "8eb982",
	}, {
		name: "systemd",
		args: args{r: strings.NewReader(`12:rdma:/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
11:hugetlb:/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
10:perf_event:/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
9:freezer:/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
8:pids:/system.slice/containerd.service/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
7:cpu,cpuacct:/system.slice/containerd.service/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
6:cpuset:/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
5:net_cls,net_prio:/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
4:blkio:/system.slice/containerd.service/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
3:devices:/system.slice/containerd.service/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
2:memory:/system.slice/containerd.service/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
1:name=systemd:/system.slice/containerd.service/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03
0::/kubepods-burstable-pod23d900f4_49e8_41ca_a4e6_ad5491dc6ba5.slice:cri-containerd:b2bf33f1747ce53a50520dd1fae8a1a2d2325ebb22e08e24116acacce335cf03`)},
		want: "b2bf33",
	}, {
		name: "cgroup v1 systemd scope",
		args: args{r: strings.NewReader("1:name=systemd:/kubepods.slice/kubepods-podb8c4ae15_ba18_4b70_a07a_3d9bc60305cf.slice/cri-containerd-110f87f92d992a417781413e62e47d518a5aa3c07dfc1aa82c60ef4edbe6fadb.scope")},
		want: "110f87",
	}, {
		name: "cgroup v2 systemd scope",
		args: args{r: strings.NewReader("0::/kubepods.slice/kubepods-podb8c4ae15_ba18_4b70_a07a_3d9bc60305cf.slice/cri-containerd-110f87f92d992a417781413e62e47d518a5aa3c07dfc1aa82c60ef4edbe6fadb.scope")},
		want: "110f87",
	}, {
		name: "cgroup v2 plain id",
		args: args{r: strings.NewReader("0::/kubepods/burstable/podf330c69b-940a-4f7e-b6a3-7f3e3ea70342/8eb9823c0781bb1c418f9dd28a93f7b956243de6f4093cb3092b129b5c8dc917")},
		want: "8eb982",
	}, {
		name: "cgroup v2 host containerd",
		args: args{r: strings.NewReader("0::/system.slice/containerd.service")},
		want: "",
	}, {
		name: "cgroup v2 namespace root",
		args: args{r: strings.NewReader("0::/")},
		want: "",
	},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, parseContainerID(tt.args.r), "parseContainerID(%v)", tt.args.r)
		})
	}
}
