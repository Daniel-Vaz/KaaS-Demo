package tofu

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision/tofurunner"
)

// workspaceState gives p a workspace whose state holds the given node root disks, by VM name, each
// backed by a volume - imported from imports[volume] where the cluster has its own copy of the image.
func workspaceState(t *testing.T, p *Provisioner, clusterID string, disks, imports map[string]string) tofurunner.State {
	t.Helper()
	ws, err := p.run.EnsureWorkspace(clusterID)
	if err != nil {
		t.Fatal(err)
	}
	var bases, nodes []string
	for path, image := range imports {
		bases = append(bases, fmt.Sprintf(`{"index_key":%q,"attributes":{"name":%q,"path":%q}}`, image, filepath.Base(path), path))
	}
	for vm, backing := range disks {
		nodes = append(nodes, fmt.Sprintf(`{"index_key":%q,"attributes":{"name":"%s-%s.qcow2","backing_store":{"path":%q}}}`, vm, clusterID, vm, backing))
	}
	state := `{"version":4,"resources":[
		{"mode":"managed","type":"libvirt_network","name":"cluster","instances":[{"attributes":{}}]},
		{"mode":"managed","type":"libvirt_volume","name":"base","instances":[` + strings.Join(bases, ",") + `]},
		{"mode":"managed","type":"libvirt_volume","name":"node","instances":[` + strings.Join(nodes, ",") + `]}]}`
	if err := os.WriteFile(filepath.Join(ws, "terraform.tfstate"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := p.run.State(ws)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// Where a golden image's NAME leads changes over a node's life: baked after the node was created from
// the fallback image, deleted once nothing new needs it. A node in service must be handed back the
// image its disk is really a clone of, or the module rebuilds it.
func TestNodesInServiceKeepTheImageTheyWereClonedFrom(t *testing.T) {
	images := t.TempDir()
	baked := filepath.Join(images, "new.qcow2")
	if err := os.WriteFile(baked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p := &Provisioner{
		cfg: Config{ImageDir: images, BaseImage: "/srv/base.qcow2"},
		run: &tofurunner.Runner{ModuleDir: t.TempDir(), WorkDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
	}
	st := workspaceState(t, p, "c1", map[string]string{
		"cp-0": "/pool/c1-base-1.qcow2", // created while new.qcow2 did not exist yet
		"w-0":  "/pool/c1-base-2.qcow2", // created from old.qcow2, which has been deleted since
		"w-1":  "/pool/c1-base-2.qcow2",
	}, map[string]string{
		"/pool/c1-base-1.qcow2": "/srv/base.qcow2",
		"/pool/c1-base-2.qcow2": "/images/old.qcow2",
	})
	got, err := p.images("c1", []provision.NodeSpec{
		{VMName: "cp-0", Image: "new.qcow2", InService: true},
		{VMName: "w-0", Image: "old.qcow2", InService: true},
		{VMName: "w-1", Image: "new.qcow2", Rebuild: true},
		{VMName: "w-2", Image: "new.qcow2"},
		{VMName: "w-3", Image: "never-baked.qcow2"},
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]nodeImage{
		"cp-0": {path: "/srv/base.qcow2", cloned: true},
		"w-0":  {path: "/images/old.qcow2", cloned: true},
		"w-1":  {path: baked}, // being rebuilt: takes the image it was asked onto
		"w-2":  {path: baked},
		"w-3":  {}, // the module's own fallback
	}
	for vm, w := range want {
		if got[vm] != w {
			t.Errorf("%s: %+v, want %+v", vm, got[vm], w)
		}
	}

	// On a remote hypervisor the disk backs straight onto the staged image, whose path is what the
	// module takes - so it must reach the module as it is, not be staged or translated again.
	st = workspaceState(t, p, "c2", map[string]string{"cp-0": "/pool/old.qcow2"}, nil)
	got, err = p.images("c2", []provision.NodeSpec{{VMName: "cp-0", Image: "new.qcow2", InService: true}}, st)
	if want := (nodeImage{path: "/pool/old.qcow2", cloned: true}); err != nil || got["cp-0"] != want {
		t.Fatalf("remote: %+v, %v; want %+v", got["cp-0"], err, want)
	}
	v := p.vars("c2", provision.NetworkSpec{}, []provision.NodeSpec{{VMName: "cp-0"}}, got, map[string]string{"/pool/old.qcow2": "/pool/elsewhere"})
	if v.Nodes[0].Image != "/pool/old.qcow2" {
		t.Errorf("the module was given %s, want the path the disk backs onto", v.Nodes[0].Image)
	}
}

// The plan check only guards the resources it is told about, by name. Renaming one in the module
// without renaming it here would switch the guard off without a sound.
func TestGuardedResourcesExistInTheModule(t *testing.T) {
	cfg := Config{ModuleDir: "../../../infra/libvirt", WorkDir: t.TempDir(), BaseImage: "/x.qcow2", SSHPublicKey: "k", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(cfg.ModuleDir, "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range append(p.run.Machines, p.run.DataDisks...) {
		typ, name, _ := strings.Cut(r, ".")
		if !strings.Contains(string(b), `resource "`+typ+`" "`+name+`"`) {
			t.Errorf("infra/libvirt declares no %s", r)
		}
	}
}

// A repair rebuilds one node from the image it is given - which is not the one the disk was cloned from
// when that has been deleted - and in a single apply: rebuilding it from the old inputs first and
// converging onto the new ones after would build the node twice.
func TestReplaceNodeRebuildsOnceFromTheImageItIsGiven(t *testing.T) {
	dir := t.TempDir()
	baked := filepath.Join(dir, "new.qcow2")
	calls := filepath.Join(dir, "calls")
	for path, body := range map[string]string{
		baked: "",
		filepath.Join(dir, "tofu"): `#!/bin/sh
echo "$@" >> ` + calls + `
case "$1" in
show) echo '{}' ;;
output) echo '{"nodes":{"value":{}},"extra_disks":{"value":{}}}' ;;
esac
`,
		filepath.Join(dir, "virsh"): "#!/bin/sh\nexit 1\n", // knows no domains, and reaches no real hypervisor
	} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := &Provisioner{
		cfg: Config{ImageDir: dir, Log: log},
		run: &tofurunner.Runner{Bin: filepath.Join(dir, "tofu"), ModuleDir: t.TempDir(), WorkDir: t.TempDir(), Log: log},
	}
	specs := []provision.NodeSpec{{VMName: "cp-0", Image: "new.qcow2", InService: true}, {VMName: "w-0", Image: "new.qcow2", Rebuild: true}}
	if err := p.ReplaceNode(t.Context(), "c1", provision.NetworkSpec{}, specs, "w-0"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	ran := string(b)
	if n := strings.Count(ran, "\napply "); n != 1 {
		t.Errorf("applied %d times, want once:\n%s", n, ran)
	}
	for _, want := range []string{`libvirt_domain.node["w-0"]`, `libvirt_volume.node["w-0"]`} {
		if !strings.Contains(ran, "-replace="+want) {
			t.Errorf("%s was not replaced:\n%s", want, ran)
		}
	}
	if strings.Contains(ran, "cp-0") || strings.Contains(ran, "libvirt_volume.extra") {
		t.Errorf("more than w-0's VM and root disk is replaced:\n%s", ran)
	}
	if b, err = os.ReadFile(filepath.Join(p.run.Workspace("c1"), "terraform.tfvars.json")); err != nil || !strings.Contains(string(b), baked) {
		t.Errorf("the module was not given %s before it was applied: %s, %v", baked, b, err)
	}
}
