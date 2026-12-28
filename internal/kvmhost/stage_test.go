package kvmhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// localHost is a Host whose "ssh" runs the remote script right here, against a pool that is a plain
// directory.
func localHost(t *testing.T) (h *Host, pool string) {
	t.Helper()
	pool, bin := t.TempDir(), t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(bin, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("virsh", `case "$3" in pool-dumpxml) echo "<path>`+pool+`</path>" ;; esac`)
	ssh := write("ssh", `for last; do :; done
PATH="`+bin+`:$PATH" exec /bin/sh -c "$last"`)
	return &Host{Addr: "kvm.example.internal", User: "kaas", SSHBin: ssh}, pool
}

// The nodes cloned from a staged image read every block they have not changed from that file for as
// long as they live. Staging a re-baked image must therefore leave the old file exactly as it was.
func TestStageImageNeverOverwritesOneInUse(t *testing.T) {
	h, pool := localHost(t)
	local := filepath.Join(t.TempDir(), "ubuntu-k8s-1.37.4.qcow2")
	stage := func(content string) string {
		t.Helper()
		if err := os.WriteFile(local, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		path, err := h.StageImage(t.Context(), "default", filepath.Base(local), local, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Fatalf("%s holds %q, want %q", path, got, content)
		}
		return path
	}

	first := stage("first bake")
	if first != filepath.Join(pool, "ubuntu-k8s-1.37.4.qcow2") {
		t.Errorf("staged as %s, want the image's own name in the pool", first)
	}
	if again := stage("first bake"); again != first {
		t.Errorf("the same image was staged again as %s", again)
	}

	second := stage("second, longer bake")
	if second == first {
		t.Fatal("a re-baked image was staged over the one running nodes are cloned from")
	}
	if got, _ := os.ReadFile(first); string(got) != "first bake" {
		t.Errorf("the first image now holds %q", got)
	}
	if again := stage("second, longer bake"); again != second {
		t.Errorf("the re-baked image was staged twice, as %s and %s", second, again)
	}
	if left, _ := filepath.Glob(filepath.Join(pool, ".*")); len(left) > 0 || !strings.HasSuffix(second, ".qcow2") {
		t.Errorf("leftovers %v, second image %s", left, second)
	}
}
