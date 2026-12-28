package kvmhost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// StageImage makes the golden image at localPath available as a volume in the hypervisor's storage
// pool, uploading it only if it isn't already there, and returns the PATH it lives at on the
// hypervisor. The volume is called name, or - for an image re-baked under a name already taken - name
// with the new image's size worked in (rebakedName). It is the remote-KVM replacement for letting the
// OpenTofu libvirt provider import the image itself.
//
// The path, not just the name, is what the caller needs: the libvirt module backs each node's root
// volume onto it (`backing_store.path`), and only this side of the seam knows where the pool
// actually is.
//
// Why this exists rather than just passing the local path to the provider and letting it import the
// image: the import streams a multi-GB qcow2 over the libvirt connection ONCE PER CLUSTER, inside
// whatever timeout the provider chose, with no resume. Staging out-of-band moves the transfer under
// our own (configurable) reconcile budget, and - the bigger win - makes it happen once per IMAGE:
// every later cluster's nodes back onto the staged volume and provision with no upload at all.
//
// Idempotent, which is what lets the reconcile loop simply retry it: an image whose staged size
// already matches the local file is left alone.
//
// A staged image is never overwritten. Every node cloned from it is a copy-on-write disk that reads
// all unchanged blocks from that very file, so putting a re-baked image in its place corrupts the root
// disk of every one of them. Uploads are renamed into place whole (upload), so a different size can
// only mean a different image, never a transfer that was cut short.
//
// Shortcuts, deliberate: the transfer is a plain `cat` over SSH into the pool's directory (so this
// assumes a dir-backed pool, which is what libvirt's `default` is) and is not resumable - an
// interrupted upload restarts. A real platform would keep golden images in an image registry the
// hypervisors pull from, not push them from the control plane.
func (h *Host) StageImage(ctx context.Context, pool, name, localPath string, emit func(string)) (string, error) {
	if !h.Remote() {
		return "", fmt.Errorf("kvmhost: StageImage called with no remote KVM host")
	}
	fi, err := os.Stat(localPath)
	if err != nil {
		return "", fmt.Errorf("kvmhost: golden image %q: %w", localPath, err)
	}
	size := fi.Size()

	remotePath, staged, err := h.stagedImage(ctx, pool, name)
	if err != nil {
		return "", err
	}
	if staged >= 0 && staged != size {
		original := name
		name = rebakedName(name, size)
		emit(fmt.Sprintf("golden image %s was rebuilt since it was staged on KVM host %s - staging the new one as %s, and leaving the old one to the nodes that run on it", original, h.Addr, name))
		if remotePath, staged, err = h.stagedImage(ctx, pool, name); err != nil {
			return "", err
		}
	}
	if staged == size {
		emit(fmt.Sprintf("golden image %s already staged on KVM host %s (%s) - skipping upload", name, h.Addr, humanSize(size)))
		return remotePath, nil
	}

	emit(fmt.Sprintf("uploading golden image %s (%s) to KVM host %s - this happens once per image; every later cluster clones it with no upload", name, humanSize(size), h.Addr))
	start := time.Now()
	if err := h.upload(ctx, pool, name, localPath); err != nil {
		return "", err
	}
	elapsed := time.Since(start)
	emit(fmt.Sprintf("staged golden image %s in %s (%.1f MB/s)", name, elapsed.Round(time.Second), float64(size)/(1<<20)/elapsed.Seconds()))
	return remotePath, nil
}

// stagedImage returns where the named volume would live in the pool, and its current size there - or
// -1 if it is absent. The path is reported either way: it is where the upload is about to put the
// image, so a caller that stages then provisions needs it on both branches.
func (h *Host) stagedImage(ctx context.Context, pool, name string) (string, int64, error) {
	script := `set -e
dir=$(virsh -c qemu:///system pool-dumpxml "$1" | sed -n 's:.*<path>\(.*\)</path>.*:\1:p' | head -1)
[ -n "$dir" ] || { echo "pool $1 has no target path (not a dir-backed pool?)" >&2; exit 1; }
f="$dir/$2"
echo "$f"
if [ -f "$f" ]; then stat -c %s "$f"; else echo missing; fi`
	out, err := h.runSSH(ctx, nil, script, pool, name)
	if err != nil {
		return "", 0, fmt.Errorf("kvmhost: inspect staged image %q on %s: %w", name, h.Addr, err)
	}
	// Line-split rather than word-split: the first line is a filesystem path, which may contain spaces.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		return "", 0, fmt.Errorf("kvmhost: unexpected reply %q inspecting staged image %q", strings.TrimSpace(out), name)
	}
	path, size := strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	if size == "missing" {
		return path, -1, nil
	}
	var n int64
	if _, err := fmt.Sscanf(size, "%d", &n); err != nil {
		return "", 0, fmt.Errorf("kvmhost: unexpected size %q for staged image %q", size, name)
	}
	return path, n, nil
}

// upload streams the local file into the pool's directory and refreshes the pool so libvirt picks
// the new volume up. It writes to a .part file and renames, so a killed transfer can never leave a
// truncated file that looks like a valid staged image to stagedSize.
func (h *Host) upload(ctx context.Context, pool, name, localPath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	// $3 is a per-upload suffix: two clusters created at once both want the same image, and sharing
	// one .part file would have them interleave into a corrupt qcow2. Each writes its own temp and
	// renames; rename is atomic, so the loser simply overwrites with identical bytes and no reader
	// ever sees a partial file.
	script := `set -e
dir=$(virsh -c qemu:///system pool-dumpxml "$1" | sed -n 's:.*<path>\(.*\)</path>.*:\1:p' | head -1)
[ -n "$dir" ] || { echo "pool $1 has no target path" >&2; exit 1; }
part="$dir/.$2.$3.part"
trap 'rm -f "$part"' EXIT
cat > "$part"
mv "$part" "$dir/$2"
trap - EXIT
virsh -c qemu:///system pool-refresh "$1" >/dev/null`
	if _, err := h.runSSH(ctx, f, script, pool, name, uploadID()); err != nil {
		return fmt.Errorf("kvmhost: upload golden image %q to %s: %w", name, h.Addr, err)
	}
	return nil
}

// rebakedName is what an image re-baked under an already staged name is staged as.
func rebakedName(name string, size int64) string {
	ext := filepath.Ext(name)
	return fmt.Sprintf("%s-%d%s", strings.TrimSuffix(name, ext), size, ext)
}

// uploadID is a short random tag distinguishing concurrent uploads of the same image.
func uploadID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

// runSSH runs a /bin/sh script on the KVM host with positional args, optionally piping stdin in as
// the payload (the image bytes).
//
// The whole remote command is passed as ONE argv element and shell-quoted by us. ssh does not quote
// what it forwards - it joins its arguments with spaces and hands the result to the remote shell -
// so a script passed as several arguments would be word-split on the far side. Note stdin is
// reserved for data, which is why the script rides on argv rather than being fed to `sh -s`.
func (h *Host) runSSH(ctx context.Context, stdin *os.File, script string, args ...string) (string, error) {
	remote := "/bin/sh -c " + shellQuote(script) + " sh" // $0=sh, then the positional args
	for _, a := range args {
		remote += " " + shellQuote(a)
	}
	cmd := exec.CommandContext(ctx, h.SSHBin, append(h.sshOpts(), remote)...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

// shellQuote wraps s in single quotes for the remote /bin/sh, escaping any single quotes within.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func humanSize(n int64) string {
	const unit = 1 << 10
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
