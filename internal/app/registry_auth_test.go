package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Daniel-Vaz/KaaS-demo/internal/registry"
)

type lateRegistry struct {
	registry.Manager
	refusals, asked int
}

func (l *lateRegistry) EnsureAuth(context.Context) error {
	if l.asked++; l.asked <= l.refusals {
		return errors.New("connection refused")
	}
	return nil
}

// TestRegistryAuthIsRetried: the API is the only process that can write the registry's sign-in settings,
// and a registry that starts together with it is not up yet when it first asks.
func TestRegistryAuthIsRetried(t *testing.T) {
	reg := &lateRegistry{refusals: 2}
	a := &App{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), RegistryAdmin: reg}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.ensureRegistryAuth(ctx, time.Millisecond)
	if reg.asked != 3 || ctx.Err() != nil {
		t.Errorf("asked %d times (%v), want 3: until it works, then never again", reg.asked, ctx.Err())
	}

	stopped, stop := context.WithCancel(context.Background())
	stop()
	down := &lateRegistry{refusals: 1 << 30}
	a.RegistryAdmin = down
	a.ensureRegistryAuth(stopped, time.Hour) // returns, or the test times out
	if down.asked != 1 {
		t.Errorf("asked %d times after being stopped, want 1", down.asked)
	}
}
