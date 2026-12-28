package procstream

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

// A tool whose context ends is interrupted rather than killed, so it still gets to write down what it
// did. The step fails either way, even if the tool then exits cleanly.
func TestCancelledToolGetsToWindDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var lines []string
	err := Run(ctx, "", os.Environ(), func(line string) {
		lines = append(lines, line)
		if line == "working" {
			cancel()
		}
	}, "sh", "-c", `trap 'echo state saved; exit 0' INT; echo working; sleep 5 >/dev/null 2>&1 & wait`)
	if !slices.Contains(lines, "state saved") {
		t.Errorf("output = %q, want the tool to have wound down", lines)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancellation", err)
	}
}

// One that ignores the interrupt is killed after the grace, so it can never hold a stop up.
func TestCancelledToolIsKilledAfterTheGrace(t *testing.T) {
	defer func(d time.Duration) { interruptGrace = d }(interruptGrace)
	interruptGrace = 100 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	began := time.Now()
	err := Run(ctx, "", os.Environ(), func(line string) {
		if line == "working" {
			cancel()
		}
	}, "sh", "-c", `trap '' INT; echo working; exec sleep 30`)
	if err == nil {
		t.Error("a killed tool must report an error")
	}
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("took %s to give up on the tool", d)
	}
}
