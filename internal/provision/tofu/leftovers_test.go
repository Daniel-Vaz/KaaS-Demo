package tofu

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/provision"
	"github.com/Daniel-Vaz/KaaS-demo/internal/provision/tofurunner"
)

// fakeLibvirt is a virsh over a directory: a file per VM ("<uuid> <state>"), disk ("<bytes written> <the
// image it reads from>") and network ("active" or not), and the XML of each VM.
func fakeLibvirt(t *testing.T, objects map[string]string) (left func() []string) {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"bin", "vm", "disk", "net", "xml"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range objects {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
shift 2; cd ` + dir + `
case "$1 $2" in
"list --all") ls vm ;;
"net-list --all") ls net ;;
"net-list --name") grep -l '^active' net/* 2>/dev/null | cut -d/ -f2 ;;
vol-list*) echo " Name   Path"; echo "-------------"; for v in $(ls disk); do echo " $v   /pool/$v"; done ;;
vol-dumpxml*) read -r written image < disk/$4
  echo "<volume><allocation unit='bytes'>$written</allocation><backingStore><path>$image</path></backingStore></volume>" ;;
vol-delete*) rm disk/$4 ;;
domuuid*) cut -d' ' -f1 vm/$2 ;;
domstate*) cut -d' ' -f2- vm/$2 ;;
dumpxml*) cat xml/$2 ;;
destroy*) [ "$(cut -d' ' -f2- vm/$2)" != "shut off" ] && echo "x shut off" > vm/$2 ;;
undefine*) [ "$(cut -d' ' -f2- vm/$2)" = "shut off" ] && rm vm/$2 ;;
net-destroy*) [ "$(cat net/$2)" = active ] && echo inactive > net/$2 ;;
net-undefine*) [ "$(cat net/$2)" = inactive ] && rm net/$2 ;;
*) echo "unexpected: virsh $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "bin", "virsh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
	return func() []string {
		var names []string
		for _, d := range []string{"vm", "disk", "net"} {
			entries, err := os.ReadDir(filepath.Join(dir, d))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				names = append(names, d+"/"+e.Name())
			}
		}
		return names
	}
}

// An apply that is cut short leaves behind whatever it had created, and OpenTofu knows of none of it.
// All of that has to go, or nothing can be created again - and nothing else may.
func TestRemoveLeftovers(t *testing.T) {
	const oldImage, newImage = "/images/old.qcow2", "/images/new.qcow2"
	disk := tfvDisk{Name: "data", SizeGB: 1, WWN: "0x5000c50000000001"}
	attached := `<domain><devices><disk><target dev="sdb"/><wwn>` + strings.TrimPrefix(disk.WWN, "0x") + `</wwn></disk></devices></domain>`
	node := func(vm, image string, disks ...tfvDisk) tfvNode {
		return tfvNode{Name: vm, Image: image, ExtraDisks: disks}
	}

	// What a node, and the cluster around it, look like in libvirt and in the state.
	vm := func(vm string) []string {
		return []string{"vm/c1-" + vm, "disk/c1-" + vm + ".qcow2", "disk/c1-" + vm + "-cloudinit.iso"}
	}
	data := func(vm string) string { return "disk/c1-" + vm + "-data.qcow2" }
	image := func(path string) string { return "disk/" + imageVolume("c1", path) }
	const network = "net/c1-net"
	// Another cluster's, and copies an operator made: none of them is ever ours to remove.
	others := []string{"vm/c10-cp-0", "disk/c10-cp-0.qcow2", "vm/c1-w-0-clone", "disk/c1-w-0-backup.qcow2", "disk/c1-w-0.qcow2.bak", "net/c10-net"}

	inService := func(vm string) provision.NodeSpec { return provision.NodeSpec{VMName: vm, InService: true} }
	for name, tc := range map[string]struct {
		last     []tfvNode            // the inputs of the interrupted apply
		specs    []provision.NodeSpec // what the cluster should be now
		recorded [][]string           // what the state knows of the objects in libvirt
		there    [][]string           // what it does not
		uuid     string               // of w-0 in the state, where that is not the one it has
		attached string               // the VM that has its data disk attached
		reads    map[string]string    // the image a disk reads from
		written  string               // a disk with something on it
		gone     [][]string
	}{
		"the first apply of a cluster": {
			last:  []tfvNode{node("cp-0", ""), node("w-0", newImage, disk)},
			specs: []provision.NodeSpec{{VMName: "cp-0"}, {VMName: "w-0"}},
			there: [][]string{vm("cp-0"), vm("w-0"), {data("w-0"), image(newImage), image("/base.qcow2"), network}},
			gone:  [][]string{vm("cp-0"), vm("w-0"), {data("w-0"), image(newImage), image("/base.qcow2"), network}},
		},
		"a worker being added": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", newImage, disk)},
			specs:    []provision.NodeSpec{inService("cp-0"), {VMName: "w-0"}},
			recorded: [][]string{vm("cp-0"), {image(oldImage), network}},
			there:    [][]string{vm("w-0"), {data("w-0"), image(newImage)}},
			reads:    map[string]string{"disk/c1-w-0.qcow2": newImage},
			gone:     [][]string{vm("w-0"), {data("w-0"), image(newImage)}},
		},
		"a worker that is not wanted any more": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", oldImage, disk)},
			specs:    []provision.NodeSpec{inService("cp-0")},
			recorded: [][]string{vm("cp-0"), {image(oldImage), network}},
			there:    [][]string{vm("w-0"), {data("w-0")}},
			gone:     [][]string{vm("w-0"), {data("w-0")}},
		},
		"a rebuild: the new VM goes, the data stays": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", newImage, disk)},
			specs:    []provision.NodeSpec{inService("cp-0"), {VMName: "w-0", Rebuild: true}},
			recorded: [][]string{vm("cp-0"), vm("w-0"), {image(oldImage), network}},
			there:    [][]string{{data("w-0"), image(newImage)}},
			uuid:     "the-old-one",
			written:  data("w-0"),
			gone:     [][]string{{"vm/c1-w-0", image(newImage)}},
		},
		"a disk being added": {
			last:     []tfvNode{node("w-0", oldImage, disk)},
			specs:    []provision.NodeSpec{inService("w-0")},
			recorded: [][]string{vm("w-0"), {image(oldImage), network}},
			there:    [][]string{{data("w-0")}},
			gone:     [][]string{{data("w-0")}},
		},
		"a disk the node is using": {
			last:     []tfvNode{node("w-0", oldImage, disk)},
			specs:    []provision.NodeSpec{inService("w-0")},
			recorded: [][]string{vm("w-0"), {image(oldImage), network}},
			there:    [][]string{{data("w-0")}},
			attached: "w-0",
		},
		"a disk with data on it that nothing accounts for": {
			last:     []tfvNode{node("w-0", oldImage, disk)},
			specs:    []provision.NodeSpec{inService("w-0")},
			recorded: [][]string{vm("w-0"), {image(oldImage), network}},
			there:    [][]string{{data("w-0")}},
			written:  data("w-0"),
		},
		"an apply that finished, but the worker never got to save the node": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", newImage, disk)},
			specs:    []provision.NodeSpec{inService("cp-0"), {VMName: "w-0"}},
			recorded: [][]string{vm("cp-0"), vm("w-0"), {data("w-0"), image(oldImage), image(newImage), network}},
		},
		"a state that was lost": {
			last:  []tfvNode{node("cp-0", oldImage), node("w-0", oldImage, disk)},
			specs: []provision.NodeSpec{inService("cp-0"), inService("w-0")},
			there: [][]string{vm("cp-0"), vm("w-0"), {data("w-0"), image(oldImage), network}},
		},
		"a state put back from before a node was added": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", oldImage, disk)},
			specs:    []provision.NodeSpec{inService("cp-0"), inService("w-0")},
			recorded: [][]string{vm("cp-0"), {image(oldImage), network}},
			there:    [][]string{vm("w-0"), {data("w-0")}},
		},
		"a state put back from before a node was rebuilt": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", newImage)},
			specs:    []provision.NodeSpec{inService("cp-0"), inService("w-0")},
			recorded: [][]string{vm("cp-0"), vm("w-0"), {image(oldImage), image(newImage), network}},
			uuid:     "the-old-one",
		},
		"a state that lost track of the disks of a node": {
			last:     []tfvNode{node("w-0", oldImage)},
			specs:    []provision.NodeSpec{inService("w-0")},
			recorded: [][]string{{"vm/c1-w-0", network}},
			there:    [][]string{{"disk/c1-w-0.qcow2", "disk/c1-w-0-cloudinit.iso", image(oldImage)}},
			reads:    map[string]string{"disk/c1-w-0.qcow2": oldImage},
		},
		"an image an operator's copy of a disk reads from": {
			last:     []tfvNode{node("cp-0", oldImage), node("w-0", newImage)},
			specs:    []provision.NodeSpec{inService("cp-0"), {VMName: "w-0"}},
			recorded: [][]string{vm("cp-0"), {image(oldImage), network}},
			there:    [][]string{vm("w-0"), {image(newImage)}},
			reads:    map[string]string{"disk/c1-w-0.qcow2": newImage, "disk/c1-w-0-backup.qcow2": newImage},
			gone:     [][]string{vm("w-0")},
		},
		"a cluster being deleted, once OpenTofu is done": {
			last:    []tfvNode{node("cp-0", oldImage), node("w-0", newImage, disk)},
			there:   [][]string{vm("cp-0"), vm("w-0"), {data("w-0"), image(oldImage), image(newImage), network}},
			reads:   map[string]string{"disk/c1-cp-0.qcow2": oldImage, "disk/c1-w-0.qcow2": newImage},
			written: data("w-0"),
			gone:    [][]string{vm("cp-0"), vm("w-0"), {data("w-0"), image(oldImage), image(newImage), network}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			objects := map[string]string{}
			for _, o := range slices.Concat(slices.Concat(tc.recorded...), slices.Concat(tc.there...), others) {
				objects[o] = map[string]string{"vm": "uuid-of-" + filepath.Base(o) + " running", "net": "active", "disk": "200704 "}[filepath.Dir(o)]
			}
			if tc.written != "" {
				objects[tc.written] = "1380352 "
			}
			for disk, path := range tc.reads {
				objects[disk] = "200704 /pool/" + imageVolume("c1", path)
			}
			for _, vm := range []string{"cp-0", "w-0"} {
				objects["xml/c1-"+vm] = "<domain/>"
			}
			if tc.attached != "" {
				objects["xml/c1-"+tc.attached] = attached
			}
			left := fakeLibvirt(t, objects)

			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			p := &Provisioner{cfg: Config{Pool: "default", Log: log}, run: &tofurunner.Runner{ModuleDir: t.TempDir(), WorkDir: t.TempDir(), Log: log}}
			ws, err := p.run.EnsureWorkspace("c1")
			if err != nil {
				t.Fatal(err)
			}
			if err := p.run.WriteVars(ws, tfvars{BaseImage: "/base.qcow2", Nodes: tc.last}); err != nil {
				t.Fatal(err)
			}
			writeState(t, ws, slices.Concat(tc.recorded...), tc.uuid)

			for _, pass := range []string{"first", "second"} { // and the second has nothing left to do
				if err := p.removeLeftovers(t.Context(), "c1", tc.specs); err != nil {
					t.Fatalf("%s pass: %v", pass, err)
				}
				want := slices.Concat(slices.Concat(tc.recorded...), slices.Concat(tc.there...), others)
				want = slices.DeleteFunc(want, func(o string) bool { return slices.Contains(slices.Concat(tc.gone...), o) })
				got := left()
				slices.Sort(want)
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s pass left\n  %s\nwant\n  %s", pass, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
				}
			}
		})
	}
}

// writeState records the given objects the way the libvirt provider does. With none, it leaves the
// empty file OpenTofu creates before it has anything to write.
func writeState(t *testing.T, ws string, objects []string, uuidOfW0 string) {
	t.Helper()
	var resources []map[string]any
	add := func(typ, name, key string, attributes map[string]any) {
		instance := map[string]any{"attributes": attributes}
		if key != "" {
			instance["index_key"] = key
		}
		resources = append(resources, map[string]any{"mode": "managed", "type": typ, "name": name, "instances": []any{instance}})
	}
	for _, o := range objects {
		name := filepath.Base(o)
		vm := strings.TrimPrefix(name, "c1-")
		switch volume := map[string]any{"name": name, "path": "/pool/" + name}; {
		case strings.HasPrefix(o, "vm/"):
			uuid := "uuid-of-" + name
			if vm == "w-0" && uuidOfW0 != "" {
				uuid = uuidOfW0
			}
			add("libvirt_domain", "node", vm, map[string]any{"uuid": uuid})
		case strings.HasPrefix(o, "net/"):
			add("libvirt_network", "cluster", "", map[string]any{})
		case strings.HasPrefix(vm, "base-"):
			add("libvirt_volume", "base", name, volume)
		case strings.HasSuffix(vm, "-cloudinit.iso"):
			add("libvirt_volume", "cloudinit", vm, volume)
		case strings.HasSuffix(vm, "-data.qcow2"):
			add("libvirt_volume", "extra", vm, volume)
		default:
			add("libvirt_volume", "node", vm, volume)
		}
	}
	var state []byte
	if len(resources) > 0 {
		var err error
		if state, err = json.Marshal(map[string]any{"version": 4, "resources": resources}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "terraform.tfstate"), state, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The cleanup looks for objects by the names the module gives them. Changing one there and not here
// would switch it off without a sound.
func TestNamesMatchTheModule(t *testing.T) {
	b, err := os.ReadFile("../../../infra/libvirt/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	module := string(b)
	const cluster, name = "${var.cluster_name}", "${each.value.name}"
	image := strings.Replace(imageVolume(cluster, "x"), "9dd4e461268c8034f5c8564e155c67a6", "${md5(each.value)}", 1)
	for resource, want := range map[string]string{
		`"libvirt_network" "cluster"`:  networkName(cluster),
		`"libvirt_volume" "base"`:      image,
		`"libvirt_volume" "node"`:      rootVolume(cluster, name),
		`"libvirt_volume" "extra"`:     extraVolume(cluster, "${each.value.node}", name),
		`"libvirt_volume" "cloudinit"`: cloudInitVolume(cluster, name),
		`"libvirt_domain" "node"`:      domainNameFor(cluster, name),
	} {
		_, body, _ := strings.Cut(module, "resource "+resource+" {")
		body, _, _ = strings.Cut(body, "\n}\n")
		if !strings.Contains(body, `= "`+want+`"`) {
			t.Errorf("infra/libvirt does not name %s %q", resource, want)
		}
	}
}
