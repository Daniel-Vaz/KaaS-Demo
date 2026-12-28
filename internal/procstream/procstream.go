// Package procstream runs external tools (tofu, ansible-playbook) while streaming their
// stdout/stderr line-by-line to an emit callback - so provisioning output shows up in the
// per-cluster event timeline. Both provision/tofu and config/ansible use it.
package procstream

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// interruptGrace is how long a tool gets to wind down once its context ends, before it is killed.
var interruptGrace = 30 * time.Second

// command prepares bin to be interrupted, not killed, when ctx ends. These tools keep records of what
// they have done and need a moment to write them: a killed `tofu apply` forgets the VMs it was creating,
// and a killed Helm leaves its release locked as "pending-install".
func command(ctx context.Context, dir string, env []string, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Cancel = func() error {
		// Not WaitDelay: that clock also runs after a tool ends by itself, and would report a success as
		// an error if some helper it left behind still held its output open.
		time.AfterFunc(interruptGrace, func() { _ = cmd.Process.Kill() })
		return cmd.Process.Signal(os.Interrupt)
	}
	return cmd
}

// CaptureInput is Capture with the given bytes fed to the command's stdin (nil = no stdin). Used by
// the kube exec agent to run `kubectl create -f -` for the per-user kubeconfig mint.
func CaptureInput(ctx context.Context, dir string, env []string, stdin []byte, emit func(string), bin string, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, env, bin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	w := &lineWriter{emit: emit}
	cmd.Stdout = &out
	cmd.Stderr = w
	err := cmd.Run()
	w.flush()
	return out.Bytes(), err
}

// Run executes bin with args in dir, streaming combined stdout+stderr lines to emit.
func Run(ctx context.Context, dir string, env []string, emit func(string), bin string, args ...string) error {
	cmd := command(ctx, dir, env, bin, args...)
	w := &lineWriter{emit: emit}
	cmd.Stdout = w
	cmd.Stderr = w
	err := cmd.Run()
	w.flush()
	return err
}

// Capture runs bin and returns its stdout bytes, streaming stderr lines to emit.
func Capture(ctx context.Context, dir string, env []string, emit func(string), bin string, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, env, bin, args...)
	var out bytes.Buffer
	w := &lineWriter{emit: emit}
	cmd.Stdout = &out
	cmd.Stderr = w
	err := cmd.Run()
	w.flush()
	return out.Bytes(), err
}

// lineWriter splits writes into lines and calls emit for each non-empty one.
type lineWriter struct {
	emit func(string)
	buf  bytes.Buffer
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil { // partial line; keep it buffered
			l.buf.Reset()
			l.buf.WriteString(line)
			break
		}
		if s := strings.TrimRight(line, "\r\n"); s != "" {
			l.emit(s)
		}
	}
	return len(p), nil
}

func (l *lineWriter) flush() {
	if s := strings.TrimRight(l.buf.String(), "\r\n"); s != "" {
		l.emit(s)
	}
	l.buf.Reset()
}
