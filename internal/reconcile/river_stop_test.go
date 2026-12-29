package reconcile

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Daniel-Vaz/KaaS-demo/internal/config"
	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store/postgres"
	"github.com/riverqueue/river"
)

// Only a step that failed because its worker was stopping is handed back. A step that ran out of time
// has really failed, and so has one that broke while nobody was stopping anything.
func TestHandBack(t *testing.T) {
	broke := errors.New("ansible: signal: interrupt")
	stopping, stop := context.WithCancel(context.Background())
	stop()
	late, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"interrupted by a stop", stopping, broke, true},
		{"finished during a stop", stopping, nil, false},
		{"ran into the job timeout", late, broke, false},
		{"failed by itself", context.Background(), broke, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := handBack(tc.ctx, tc.err)
			if errors.Is(got, context.Canceled) != tc.want {
				t.Fatalf("handBack = %v, want handed back = %v", got, tc.want)
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("handBack = %v lost the step's own error %v", got, tc.err)
			}
		})
	}
}

// The API process shares the store and never starts the queue; closing it must not wait for one.
func TestStopWithoutStart(t *testing.T) {
	(&River{}).Stop()
}

// interruptedInit is a control-plane init that runs until it is interrupted, and then reports it the
// way a real tool does: with nothing in the error to say who interrupted it.
type interruptedInit struct {
	*config.Fake
	running chan struct{}
}

func (s *interruptedInit) InitControlPlane(ctx context.Context, _ *domain.Cluster) ([]byte, string, error) {
	close(s.running)
	<-ctx.Done()
	return nil, "", errors.New("ansible: signal: interrupt")
}

// TestStoppedWorkerHandsItsClusterOver is the whole promise in one piece: a worker is stopped halfway
// through a step, and the next one carries on with that cluster within seconds. The job used to stay
// marked as running, which kept every worker off the cluster until River rescued it over an hour later.
//
// It needs the real queue: KAAS_TEST_DATABASE_URL names a throwaway Postgres database.
func TestStoppedWorkerHandsItsClusterOver(t *testing.T) {
	dsn := os.Getenv("KAAS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set KAAS_TEST_DATABASE_URL to a throwaway Postgres database to run this")
	}
	ctx := context.Background()
	st, err := postgres.New(ctx, dsn, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	id := "stop-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := st.CreateCluster(&domain.Cluster{
		ID: id, Name: id, K8sVersion: "1.36.2", Size: "small", NodePools: pool(1), CNI: "cilium",
		Provider: domain.ProviderKVM, Phase: domain.PhaseInfraReady, Generation: 1,
	}); err != nil {
		t.Fatal(err)
	}

	step := &interruptedInit{Fake: config.NewFake(), running: make(chan struct{})}
	first, _ := newTestReconciler(t)
	first.Store, first.Cfg = st, step
	stopped, err := newRiver(ctx, st.Pool(), first, first.Log, 10*time.Minute, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if err := stopped.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-step.running:
	case <-time.After(20 * time.Second):
		t.Fatal("the step never started")
	}
	stopped.Stop()

	var state string
	var attempt, failures int
	if err := st.Pool().QueryRow(ctx, `SELECT state, attempt, coalesce(cardinality(errors), 0)
		FROM river_job WHERE args->>'cluster_id' = $1 ORDER BY id DESC LIMIT 1`, id).Scan(&state, &attempt, &failures); err != nil {
		t.Fatal(err)
	}
	if state != "available" || attempt != 0 || failures != 0 {
		t.Errorf("job left %s with attempt %d and %d failures, want it available and unspent", state, attempt, failures)
	}

	second, _ := newTestReconciler(t)
	second.Store = st
	next, err := newRiver(ctx, st.Pool(), second, second.Log, 10*time.Minute, stopGrace)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer next.Stop()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := st.GetCluster(id)
		if err != nil {
			t.Fatal(err)
		}
		if c.Phase != domain.PhaseInfraReady {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the next worker never picked the cluster up")
		}
	}
}

// TestParkedMaintenanceIsPickedUp: versions that kept a cluster in its phase after a failed backup left
// its job parked for hours. An update has to release such a cluster, not wait for the job to come up.
// A cluster that is being built keeps its backoff.
func TestParkedMaintenanceIsPickedUp(t *testing.T) {
	dsn := os.Getenv("KAAS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set KAAS_TEST_DATABASE_URL to a throwaway Postgres database to run this")
	}
	ctx := context.Background()
	st, err := postgres.New(ctx, dsn, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	r, _ := newTestReconciler(t)
	r.Store = st
	queue, err := newRiver(ctx, st.Pool(), r, r.Log, 10*time.Minute, stopGrace)
	if err != nil {
		t.Fatal(err)
	}

	add := func(phase domain.Phase) string {
		id := "parked-" + strings.ToLower(string(phase)) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		if err := st.CreateCluster(&domain.Cluster{
			ID: id, Name: id, K8sVersion: "1.36.2", Size: "small", CNI: "cilium", ControlPlanes: 1,
			Provider: domain.ProviderVSphere, Phase: phase, Generation: 1, ObservedGeneration: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := queue.client.Insert(ctx, ReconcileArgs{ClusterID: id}, &river.InsertOpts{
			Queue: river.QueueDefault, ScheduledAt: time.Now().Add(18 * time.Hour),
			UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: uniqueActiveStates},
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stuck, building := add(domain.PhaseSnapshottingEtcd), add(domain.PhaseInfraReady)

	if err := queue.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer queue.Stop()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := st.GetCluster(stuck)
		if err != nil {
			t.Fatal(err)
		}
		if c.Phase == domain.PhaseReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster is still %s, waiting for its parked job", c.Phase)
		}
	}
	if c, err := st.GetCluster(building); err != nil || c.Phase != domain.PhaseInfraReady {
		t.Fatalf("a cluster being built lost its backoff: %s (%v)", c.Phase, err)
	}
}
