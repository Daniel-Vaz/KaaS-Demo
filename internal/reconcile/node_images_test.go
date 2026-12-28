package reconcile

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/catalog"
	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
)

// specProv records every EnsureNodes and ReplaceNode call, so a test can see what each node was asked
// to be.
type specProv struct {
	*provision.Fake
	calls    [][]provision.NodeSpec
	replaced []string // the nodes ReplaceNode was called for
}

func (p *specProv) EnsureNodes(ctx context.Context, clusterID string, net provision.NetworkSpec, specs []provision.NodeSpec) ([]provision.ProvisionedNode, error) {
	p.calls = append(p.calls, specs)
	return p.Fake.EnsureNodes(ctx, clusterID, net, specs)
}

func (p *specProv) ReplaceNode(ctx context.Context, clusterID string, net provision.NetworkSpec, specs []provision.NodeSpec, vmName string) error {
	p.calls, p.replaced = append(p.calls, specs), append(p.replaced, vmName)
	return p.Fake.ReplaceNode(ctx, clusterID, net, specs, vmName)
}

// An in-place Kubernetes upgrade moves the cluster to a version its VMs were not cloned from. Every
// later edit converges the VMs again, and must hand each one the image it already has: with the
// cluster's new image instead, OpenTofu destroys and rebuilds them all at once - which is how one
// add-on toggle took out a whole cluster, control plane and etcd included.
func TestNodesKeepTheirImageAfterAKubernetesUpgrade(t *testing.T) {
	r, st := newTestReconcilerWithCatalog(t, upgradeChainCatalog(t))
	prov := &specProv{Fake: provision.NewFake()}
	r.Prov = prov
	c := &domain.Cluster{
		ID: "img", Name: "up", Size: "small", Phase: domain.PhasePending, Generation: 1, NodePools: pool(1),
		Bundle: "2025.1", OSImage: "ubuntu-22.04", K8sVersion: "1.35.6", CNI: "cilium", CNIVersion: "1.19.5",
	}
	_ = st.CreateCluster(c)
	converge(t, r, st, "img")
	for _, s := range prov.calls[0] {
		if s.InService || s.Rebuild {
			t.Errorf("%s is being created, yet its spec says %+v", s.VMName, s)
		}
	}

	got, _ := st.GetCluster("img")
	got.TargetBundle = "2025.3" // Kubernetes 1.36.2, same OS: upgraded in place
	got.Generation++
	_ = st.UpdateCluster(got)
	converge(t, r, st, "img")

	// The next edit adds a worker.
	got, _ = st.GetCluster("img")
	if got.K8sVersion != "1.36.2" {
		t.Fatalf("k8s = %s, want the upgrade to have reached 1.36.2", got.K8sVersion)
	}
	got.NodePools = pool(2)
	got.Generation++
	_ = st.UpdateCluster(got)
	prov.calls = nil
	converge(t, r, st, "img")

	was, now := catalog.GoldenImageName("ubuntu-22.04", "1.35.6"), catalog.GoldenImageName("ubuntu-22.04", "1.36.2")
	want := map[string]string{"up-cp-0": was, "up-default-0": was, "up-default-1": now}
	if len(prov.calls) == 0 {
		t.Fatal("the edit converged no VMs")
	}
	for _, s := range prov.calls[len(prov.calls)-1] {
		if s.Image != want[s.VMName] {
			t.Errorf("%s: image %s, want %s", s.VMName, s.Image, want[s.VMName])
		}
		if existing := s.VMName != "up-default-1"; s.InService != existing || s.Rebuild {
			t.Errorf("%s: InService=%v Rebuild=%v, want InService=%v and no rebuild", s.VMName, s.InService, s.Rebuild, existing)
		}
	}
	after, _ := st.GetCluster("img")
	for _, n := range after.Nodes {
		if n.Image != want[n.VMName] {
			t.Errorf("%s is recorded as cloned from %s, want %s", n.VMName, n.Image, want[n.VMName])
		}
	}
}

// Rolling nodes onto a new OS is the one thing that may rebuild a VM, and it does so one at a time:
// every other node is in service while it happens.
func TestOSUpgradeRebuildsOneNodePerCall(t *testing.T) {
	r, st := newTestReconcilerWithCatalog(t, upgradeChainCatalog(t))
	prov := &specProv{Fake: provision.NewFake()}
	r.Prov = prov
	c := &domain.Cluster{
		ID: "roll", Name: "osup", Size: "small", Phase: domain.PhasePending, Generation: 1,
		ControlPlanes: 3, APIVIP: "192.168.122.240", NodePools: pool(2),
		Bundle: "2025.3", OSImage: "ubuntu-22.04", K8sVersion: "1.36.2", CNI: "cilium", CNIVersion: "1.19.5",
	}
	_ = st.CreateCluster(c)
	converge(t, r, st, "roll")
	got, _ := st.GetCluster("roll")
	got.TargetBundle = "2026.1"
	got.Generation++
	_ = st.UpdateCluster(got)
	prov.calls = nil
	converge(t, r, st, "roll")

	rebuilt := map[string]bool{}
	for i, specs := range prov.calls {
		var now []string
		for _, s := range specs {
			if s.Rebuild {
				now = append(now, s.VMName)
				rebuilt[s.VMName] = true
			}
			if s.InService == s.Rebuild {
				t.Errorf("call %d: %s has InService=%v and Rebuild=%v, want exactly one", i, s.VMName, s.InService, s.Rebuild)
			}
		}
		if len(now) != 1 {
			t.Errorf("call %d rebuilds %v, want exactly one node", i, now)
		}
	}
	if len(rebuilt) != 5 {
		t.Errorf("rebuilt %v, want all 5 nodes", rebuilt)
	}
}

// imageStock is a provisioner that can clone only from the images listed.
type imageStock struct {
	*provision.Fake
	images []string
}

func (p imageStock) ImageAvailable(name string) error {
	if slices.Contains(p.images, name) {
		return nil
	}
	return fmt.Errorf("no image %q", name)
}

// A node that has been through an in-place upgrade outlives the image it was cloned from: nothing new
// uses that one, so it gets deleted. The node must still be repairable, from the image its cluster is
// on now.
func TestRepairImage(t *testing.T) {
	r, _ := newTestReconcilerWithCatalog(t, upgradeChainCatalog(t))
	was, now := catalog.GoldenImageName("ubuntu-22.04", "1.35.6"), catalog.GoldenImageName("ubuntu-22.04", "1.36.2")
	c := &domain.Cluster{ID: "ri", Name: "ri", OSImage: "ubuntu-22.04", K8sVersion: "1.36.2"}
	for name, tc := range map[string]struct {
		cloned string
		stock  []string
		want   string
	}{
		"like for like while its image exists": {was, []string{was, now}, was},
		"its image is gone":                    {was, []string{now}, now},
		"its image was never recorded":         {"", []string{now}, now},
		"neither exists: name its own":         {was, nil, was},
	} {
		r.Prov = imageStock{provision.NewFake(), tc.stock}
		if got := r.repairImage(c, domain.Node{VMName: "ri-default-0", Image: tc.cloned}); got != tc.want {
			t.Errorf("%s: rebuilt from %s, want %s", name, got, tc.want)
		}
	}
}

// Rebuilding a broken node tells the provisioner which image to use, and that every other node is in
// service - with the image it was cloned from, whatever the broken one is getting.
func TestRepairRebuildsOnlyTheBrokenNode(t *testing.T) {
	r, st := newTestReconcilerWithCatalog(t, upgradeChainCatalog(t))
	prov := &specProv{Fake: provision.NewFake()}
	r.Prov = prov
	c := &domain.Cluster{
		ID: "fix", Name: "fix", Size: "small", Phase: domain.PhasePending, Generation: 1, NodePools: pool(2),
		Bundle: "2025.1", OSImage: "ubuntu-22.04", K8sVersion: "1.35.6", CNI: "cilium", CNIVersion: "1.19.5",
	}
	_ = st.CreateCluster(c)
	converge(t, r, st, "fix")
	got, _ := st.GetCluster("fix")
	prov.calls = nil

	was, now := catalog.GoldenImageName("ubuntu-22.04", "1.35.6"), catalog.GoldenImageName("ubuntu-22.04", "1.36.2")
	if _, err := r.recreateNodeVM(t.Context(), got, nodeByName(got.Nodes, "fix-default-1"), now, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prov.replaced, []string{"fix-default-1"}) {
		t.Errorf("rebuilt %v, want fix-default-1 once", prov.replaced)
	}
	for i, specs := range prov.calls {
		for _, s := range specs {
			want := provision.NodeSpec{Image: was, InService: true}
			if s.VMName == "fix-default-1" {
				want = provision.NodeSpec{Image: now, Rebuild: true}
			}
			if s.Image != want.Image || s.InService != want.InService || s.Rebuild != want.Rebuild {
				t.Errorf("call %d: %s is asked for %+v, want %+v", i, s.VMName, s, want)
			}
		}
	}
	if n := nodeByName(got.Nodes, "fix-default-1"); n.Image != now {
		t.Errorf("the rebuilt node is recorded as cloned from %s, want %s", n.Image, now)
	}
}
