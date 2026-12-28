package tofu

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision/tofurunner"
)

// TestRemoveLeftovers against the real thing: a running VM, its disks and its network. What virsh
// prints, and what it refuses to remove, is not something to assume.
func TestLibvirtRemovesWhatAnInterruptedApplyLeft(t *testing.T) {
	requireLibvirt(t)
	p := newTestProvisioner(t)
	p.cfg.Pool = "default"
	p.run = &tofurunner.Runner{ModuleDir: t.TempDir(), WorkDir: t.TempDir(), Log: p.cfg.Log}
	const id = "kaastest-left"
	defer defineMinimalDomain(t, id+"-w-0")() // its disk has a name the module never uses, so it has to stay

	volumes := []string{rootVolume(id, "w-0"), cloudInitVolume(id, "w-0"), extraVolume(id, "w-0", "data"), imageVolume(id, "/images/a.qcow2")}
	slices.Reverse(volumes) // the image first, because the root disk reads from it
	for _, v := range volumes {
		args := []string{"vol-create-as", "default", v, "1M", "--format", "qcow2"}
		if v == rootVolume(id, "w-0") {
			args = append(args, "--backing-vol", imageVolume(id, "/images/a.qcow2"), "--backing-vol-format", "qcow2")
		}
		if out, err := virshT(t, args...); err != nil {
			t.Fatalf("create %s: %v\n%s", v, err, out)
		}
		defer virshT(t, "vol-delete", "--pool", "default", v)
	}
	network := filepath.Join(t.TempDir(), "net.xml")
	if err := os.WriteFile(network, []byte("<network><name>"+networkName(id)+"</name><bridge name='kaastestleft'/></network>"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"net-define", network}, {"net-start", networkName(id)}} {
		if out, err := virshT(t, args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	defer virshT(t, "net-undefine", networkName(id))
	defer virshT(t, "net-destroy", networkName(id))

	ws, err := p.run.EnsureWorkspace(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.run.WriteVars(ws, tfvars{Nodes: []tfvNode{{Name: "w-0", Image: "/images/a.qcow2", ExtraDisks: []tfvDisk{{Name: "data"}, {Name: "kept"}}}}}); err != nil {
		t.Fatal(err)
	}
	// Something written to a second extra disk: no leftover, whoever has lost track of it.
	written := extraVolume(id, "w-0", "kept")
	content := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(content, make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"vol-create-as", "default", written, "2M"}, {"vol-upload", "--pool", "default", written, content}} {
		if out, err := virshT(t, args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	defer virshT(t, "vol-delete", "--pool", "default", written)
	uuid, err := virshT(t, "domuuid", id+"-w-0")
	if err != nil {
		t.Fatalf("domuuid: %v\n%s", err, uuid)
	}
	all := append([]string{id + "-w-0", id + "-w-0-root.qcow2", networkName(id), written}, volumes...)
	for _, step := range []struct {
		name, state string
		specs       []provision.NodeSpec
		want        []string
	}{
		{"in service, state lost", "", []provision.NodeSpec{{VMName: "w-0", InService: true}}, all},
		{"recorded, but the worker never got to save the node", `{"version":4,"resources":[
			{"mode":"managed","type":"libvirt_network","name":"cluster","instances":[{"attributes":{}}]},
			{"mode":"managed","type":"libvirt_domain","name":"node","instances":[{"index_key":"w-0","attributes":{"uuid":"` + strings.TrimSpace(uuid) + `"}}]},
			{"mode":"managed","type":"libvirt_volume","name":"node","instances":[{"index_key":"w-0","attributes":{"name":"` + rootVolume(id, "w-0") + `"}}]},
			{"mode":"managed","type":"libvirt_volume","name":"cloudinit","instances":[{"index_key":"w-0","attributes":{"name":"` + cloudInitVolume(id, "w-0") + `"}}]},
			{"mode":"managed","type":"libvirt_volume","name":"extra","instances":[{"index_key":"w-0/data","attributes":{"name":"` + extraVolume(id, "w-0", "data") + `"}}]}]}`,
			[]provision.NodeSpec{{VMName: "w-0"}}, all}, // its image is not recorded, but its disk reads from it
		{"unrecorded", "", []provision.NodeSpec{{VMName: "w-0"}}, []string{id + "-w-0-root.qcow2", written}},
		{"nothing left to do", "", []provision.NodeSpec{{VMName: "w-0"}}, []string{id + "-w-0-root.qcow2", written}},
		{"the cluster is being deleted", "", nil, []string{id + "-w-0-root.qcow2"}},
	} {
		if err := os.WriteFile(filepath.Join(ws, "terraform.tfstate"), []byte(step.state), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := p.removeLeftovers(t.Context(), id, step.specs); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var got []string
		for _, list := range [][]string{{"list", "--all", "--name"}, {"net-list", "--all", "--name"}, {"vol-list", "default"}} {
			out, err := virshT(t, list...)
			if err != nil {
				t.Fatalf("%v: %v\n%s", list, err, out)
			}
			for _, line := range strings.Split(out, "\n") {
				if name, _, _ := strings.Cut(strings.TrimSpace(line), " "); strings.HasPrefix(name, id) {
					got = append(got, name)
				}
			}
		}
		slices.Sort(got)
		slices.Sort(step.want)
		if !slices.Equal(got, step.want) {
			t.Errorf("%s: left %v, want %v", step.name, got, step.want)
		}
	}
}
