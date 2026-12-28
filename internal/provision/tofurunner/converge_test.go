package tofurunner

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
)

// fakeTofu is a Runner whose tofu logs its arguments and answers `show` with a canned plan. The
// returned function lists the subcommands run so far.
func fakeTofu(t *testing.T, plan string) (r *Runner, ws string, ran func() []string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	calls, planPath := filepath.Join(dir, "calls"), write("plan.json", plan, 0o644)
	bin := write("tofu", `#!/bin/sh
echo "$@" >> `+calls+`
case "$1" in
show) cat `+planPath+` ;;
output) echo '{"nodes":{"value":{}}}' ;;
esac
`, 0o755)
	r = &Runner{
		Bin: bin, ModuleDir: t.TempDir(), WorkDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Machines: []string{"libvirt_domain.node", "libvirt_volume.node"}, DataDisks: []string{"libvirt_volume.extra"},
	}
	ws, err := r.EnsureWorkspace("c1")
	if err != nil {
		t.Fatal(err)
	}
	return r, ws, func() []string {
		b, _ := os.ReadFile(calls)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

func applied(calls []string) bool {
	return slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "apply") })
}

// change is one entry of a plan as `tofu show -json` prints it.
func change(typ, name, key, actions, reason string) string {
	return `{"address":"` + typ + `.` + name + `[\"` + key + `\"]","type":"` + typ + `","name":"` + name + `","index":"` + key +
		`","action_reason":"` + reason + `","change":{"actions":[` + actions + `]}}`
}

func plan(changes ...string) string {
	return `{"format_version":"1.2","resource_changes":[` + strings.Join(changes, ",") + `]}`
}

const replace, destroy, create = `"delete","create"`, `"delete"`, `"create"`

func TestApplyRefusesToDestroyWhatIsInUse(t *testing.T) {
	// What OpenTofu really planned when an add-on was toggled on a cluster whose Kubernetes had been
	// upgraded in place: every node's image had moved.
	incident := plan(
		change("libvirt_domain", "node", "cp-0", replace, "replace_by_triggers"),
		change("libvirt_domain", "node", "w-0", replace, "replace_by_triggers"),
		change("libvirt_volume", "node", "cp-0", replace, "replace_by_triggers"),
		change("libvirt_volume", "node", "w-0", replace, "replace_by_triggers"),
	)
	cp := provision.NodeSpec{VMName: "cp-0", InService: true}
	for name, tc := range map[string]struct {
		plan    string
		specs   []provision.NodeSpec
		refused []string // addresses the error must name; none = the plan is applied
	}{
		"every node rebuilt under an unrelated edit": {incident,
			[]provision.NodeSpec{cp, {VMName: "w-0", InService: true}},
			[]string{`libvirt_domain.node["cp-0"]`, `libvirt_volume.node["w-0"]`}},
		"a roll that would take a second node with it": {incident,
			[]provision.NodeSpec{cp, {VMName: "w-0", Rebuild: true}},
			[]string{`libvirt_volume.node["cp-0"]`}},
		"a roll of one node": {
			plan(change("libvirt_domain", "node", "w-0", replace, "replace_by_triggers"), change("libvirt_domain", "node", "cp-0", `"no-op"`, "")),
			[]provision.NodeSpec{cp, {VMName: "w-0", Rebuild: true}}, nil},
		"a repair of a node the caller still calls in service": {
			plan(change("libvirt_domain", "node", "cp-0", replace, "replace_by_request")),
			[]provision.NodeSpec{cp}, []string{`libvirt_domain.node["cp-0"]`}},
		"a worker added and another removed": {
			plan(change("libvirt_domain", "node", "w-1", create, ""), change("libvirt_domain", "node", "w-0", destroy, "delete_because_each_key")),
			[]provision.NodeSpec{cp, {VMName: "w-1"}}, nil},
		"a node whose creation failed half way": {
			plan(change("libvirt_domain", "node", "cp-0", replace, "replace_because_tainted")),
			[]provision.NodeSpec{cp}, nil},
		"an extra disk removed": {
			plan(change("libvirt_volume", "extra", "cp-0/data", destroy, "delete_because_each_key")),
			[]provision.NodeSpec{cp}, nil},
		"an extra disk emptied": {
			plan(change("libvirt_volume", "extra", "w-0/data", replace, "replace_because_cannot_update")),
			[]provision.NodeSpec{cp, {VMName: "w-0", Rebuild: true}}, []string{`libvirt_volume.extra["w-0/data"]`}},
		"something else on the node replaced": {
			plan(change("libvirt_cloudinit_disk", "node", "cp-0", replace, "replace_because_cannot_update")),
			[]provision.NodeSpec{cp}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			r, ws, ran := fakeTofu(t, tc.plan)
			_, err := r.Apply(t.Context(), ws, "c1", tc.specs)
			if len(tc.refused) == 0 {
				if err != nil || !applied(ran()) {
					t.Fatalf("err = %v, ran %q; want the plan applied", err, ran())
				}
				return
			}
			if err == nil || applied(ran()) {
				t.Fatalf("err = %v, ran %q; want it refused before anything is applied", err, ran())
			}
			for _, addr := range tc.refused {
				if !strings.Contains(err.Error(), addr) {
					t.Errorf("error does not name %s: %v", addr, err)
				}
			}
		})
	}
}

// What is applied has to be the plan that was checked, not a new one computed after the check.
func TestApplyAppliesTheCheckedPlan(t *testing.T) {
	r, ws, ran := fakeTofu(t, plan())
	if _, err := r.Apply(t.Context(), ws, "c1", nil, `libvirt_domain.node["w-0"]`); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"init -input=false -no-color",
		`plan -input=false -no-color -out=converge.tfplan -replace=libvirt_domain.node["w-0"]`,
		"show -json -no-color converge.tfplan",
		"apply -input=false -no-color converge.tfplan",
		"output -json -no-color",
	}
	if got := ran(); !slices.Equal(got, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Repairing one node must not take another with it.
func TestRepairGuardsTheOtherNodes(t *testing.T) {
	broken, request := `libvirt_domain.node["w-0"]`, change("libvirt_domain", "node", "w-0", replace, "replace_by_request")
	specs := []provision.NodeSpec{{VMName: "cp-0", InService: true}, {VMName: "w-0", Rebuild: true}}
	r, ws, ran := fakeTofu(t, plan(request))
	if _, err := r.Apply(t.Context(), ws, "c1", specs, broken); err != nil || !applied(ran()) {
		t.Errorf("err = %v, ran %q; want w-0 repaired", err, ran())
	}
	r, ws, ran = fakeTofu(t, plan(request, change("libvirt_volume", "node", "cp-0", replace, "replace_by_triggers")))
	if _, err := r.Apply(t.Context(), ws, "c1", specs, broken); err == nil || applied(ran()) {
		t.Errorf("err = %v, ran %q; want the repair refused for rebuilding cp-0 too", err, ran())
	}
}

func TestRebuildAddrsSkipsANodeAlreadyRebuilt(t *testing.T) {
	r, ws, _ := fakeTofu(t, plan())
	r.Machines = []string{"vsphere_virtual_machine.node"}
	specs := []provision.NodeSpec{
		{VMName: "w-0", Image: "new", Rebuild: true},
		{VMName: "cp-0", Image: "new", InService: true},
	}
	state := func(image string) string {
		return `{"version":4,"resources":[{"mode":"managed","type":"terraform_data","name":"node_image","instances":[
			{"index_key":"w-0","attributes":{"input":{"type":"string","value":"` + image + `"}}}]}]}`
	}
	want := []string{`vsphere_virtual_machine.node["w-0"]`}
	for name, tc := range map[string]struct {
		state, broken string
		want          []string
	}{
		"still on the old image":                    {state("old"), "", want},
		"rebuilt by an earlier attempt":             {state("new"), "", nil},
		"created before the module recorded images": {`{"version":4,"resources":[]}`, "", want},
		"on the right image, but broken":            {state("new"), "w-0", want},
		"another node is the broken one":            {state("new"), "cp-0", []string{`vsphere_virtual_machine.node["cp-0"]`}},
	} {
		if err := os.WriteFile(filepath.Join(ws, "terraform.tfstate"), []byte(tc.state), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := r.RebuildAddrs(ws, specs, tc.broken)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tc.want)
		}
	}
}
