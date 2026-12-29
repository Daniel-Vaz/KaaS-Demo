package reconcile

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestSetUpIsRepeatedUntilItWorks: Vault and the registry often start together with the platform and
// answer later. The set-up used to run once, so their mount and projects were missing until the worker
// was restarted.
func TestSetUpIsRepeatedUntilItWorks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	setUps, sweeps, sweepsWhileDown := 0, 0, 0
	setUpAndSweep(ctx, time.Millisecond, func(context.Context) error {
		if setUps++; setUps < 3 {
			return errors.New("connection refused")
		}
		return nil
	}, func(context.Context) {
		if setUps < 3 {
			sweepsWhileDown++
		}
		if sweeps++; sweeps == 10 {
			cancel()
		}
	})
	if setUps != 3 {
		t.Errorf("set up %d times, want 3: repeated until it works, then never again", setUps)
	}
	if sweeps != 10 {
		t.Errorf("swept %d times, want 10: the sweeps go on after the set-up", sweeps)
	}
	if sweepsWhileDown != 2 {
		t.Errorf("swept %d times before the set-up worked, want 2: a set-up that fails must not hold up the sweeps", sweepsWhileDown)
	}
}
