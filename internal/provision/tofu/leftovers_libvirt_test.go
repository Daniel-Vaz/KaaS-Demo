package tofu

import (
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/provision/tofurunner"
)

// An apply cut short while a VM boots, or while an image is being imported, leaves behind things
// OpenTofu has no record of - and fails on them forever after. They have to go, and nothing else may:
// not a recorded image, and not a single thing in a workspace that has lost its state.
func TestLibvirtRemovesWhatAnInterruptedApplyLeft(t *testing.T) {
	requireLibvirt(t)
	p := newTestProvisioner(t)
	p.cfg.Pool = "default"
	p.run = &tofurunner.Runner{ModuleDir: t.TempDir(), WorkDir: t.TempDir(), Log: p.cfg.Log}
	const id = "kaastest-left"
	defer defineMinimalDomain(t, id+"-w-0")()
	recorded, partial := id+"-base-recorded.qcow2", id+"-base-partial.qcow2"
	for _, v := range []string{recorded, partial} {
		if out, err := virshT(t, "vol-create-as", "default", v, "1M", "--format", "qcow2"); err != nil {
			t.Fatalf("create %s: %v\n%s", v, err, out)
		}
		defer virshT(t, "vol-delete", "--pool", "default", v)
	}
	exists := func() (domain, root, kept, half bool) {
		doms, _ := virshT(t, "list", "--all", "--name")
		vols, _ := virshT(t, "vol-list", "default")
		return strings.Contains(doms, id+"-w-0"), strings.Contains(vols, id+"-w-0-root.qcow2"), strings.Contains(vols, recorded), strings.Contains(vols, partial)
	}

	// No state at all: these could be a running cluster's.
	if err := p.removeLeftovers(t.Context(), id, tofurunner.State{}); err != nil {
		t.Fatal(err)
	}
	if d, r, k, h := exists(); !d || !r || !k || !h {
		t.Fatalf("a workspace without state lost something: domain=%v root=%v images=%v,%v", d, r, k, h)
	}

	st := workspaceState(t, p, id, map[string]string{"w-0": "/pool/" + recorded}, map[string]string{"/pool/" + recorded: "/images/a.qcow2"})
	if err := p.removeLeftovers(t.Context(), id, st); err != nil {
		t.Fatal(err)
	}
	if d, r, k, h := exists(); d || !r || !k || h {
		t.Errorf("domain=%v root disk=%v recorded image=%v partial image=%v, want only the domain and the partial image gone", d, r, k, h)
	}
	// And a second pass has nothing left to do.
	if err := p.removeLeftovers(t.Context(), id, st); err != nil {
		t.Errorf("second pass: %v", err)
	}
}
