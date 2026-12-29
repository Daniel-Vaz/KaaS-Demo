package reconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Daniel-Vaz/KaaS-demo/internal/config"
	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/health"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store"
)

// maintenanceCfg counts the attempts at each periodic operation and fails them while down is set.
// blind fails the look at etcd that decides whether a defragmentation is wanted at all.
type maintenanceCfg struct {
	config.Fake
	down, blind bool
	attempts    map[domain.MaintenanceKind]int
}

func (m *maintenanceCfg) attempt(kind domain.MaintenanceKind) error {
	m.attempts[kind]++
	if m.down {
		return errors.New("control plane unreachable")
	}
	return nil
}

func (m *maintenanceCfg) SnapshotEtcd(ctx context.Context, c *domain.Cluster) (domain.EtcdSnapshot, []byte, error) {
	if err := m.attempt(domain.MaintenanceBackup); err != nil {
		return domain.EtcdSnapshot{}, nil, err
	}
	return m.Fake.SnapshotEtcd(ctx, c)
}

func (m *maintenanceCfg) RenewCerts(_ context.Context, _ *domain.Cluster, _ time.Time) ([]byte, time.Time, error) {
	if err := m.attempt(domain.MaintenanceCerts); err != nil {
		return nil, time.Time{}, err
	}
	return []byte("renewed"), time.Now().AddDate(1, 0, 0), nil
}

func (m *maintenanceCfg) EtcdStatus(context.Context, *domain.Cluster) (domain.EtcdStatus, error) {
	if m.blind {
		return domain.EtcdStatus{}, m.attempt(domain.MaintenanceEtcd)
	}
	st := fragmented(500*mib, 0.60, 1)
	st.ObservedAt = time.Now()
	return st, nil
}

func (m *maintenanceCfg) DefragEtcd(context.Context, *domain.Cluster, float64) (domain.EtcdStatus, error) {
	if err := m.attempt(domain.MaintenanceEtcd); err != nil {
		return domain.EtcdStatus{}, err
	}
	now := time.Now()
	st := fragmented(200*mib, 0, 1)
	st.ObservedAt, st.DefraggedAt = now, &now
	return st, nil
}

// maintained sets up a Ready cluster on which exactly one kind of maintenance is due.
func maintained(t *testing.T, kind domain.MaintenanceKind) (*Reconciler, store.Store, *maintenanceCfg, string) {
	t.Helper()
	r, st := newTestReconciler(t)
	cfg := &maintenanceCfg{attempts: map[domain.MaintenanceKind]int{}}
	r.Cfg = cfg
	c := readyCluster(t, r, st, "m-"+string(kind))
	switch kind {
	case domain.MaintenanceCerts:
		r.CertRenewWindow = 30 * 24 * time.Hour
		soon := time.Now().Add(24 * time.Hour)
		c.CertNotAfter = &soon
	case domain.MaintenanceBackup:
		r.SnapshotPolicy = snapshotTestPolicy()
	case domain.MaintenanceEtcd:
		r.EtcdPolicy = etcdTestPolicy()
	}
	if err := st.UpdateCluster(c); err != nil {
		t.Fatal(err)
	}
	return r, st, cfg, c.ID
}

// passTheWait moves a recorded retry into the past, as if the pause had gone by.
func passTheWait(t *testing.T, st store.Store, id string, kind domain.MaintenanceKind) {
	t.Helper()
	c, err := st.GetCluster(id)
	if err != nil {
		t.Fatal(err)
	}
	retry, ok := c.MaintenanceRetries[kind]
	if !ok {
		t.Fatalf("no retry recorded: %+v", c.MaintenanceRetries)
	}
	retry.At = time.Now().Add(-time.Second)
	c.MaintenanceRetries[kind] = retry
	if err := st.UpdateCluster(c); err != nil {
		t.Fatal(err)
	}
}

var maintenanceKinds = []domain.MaintenanceKind{domain.MaintenanceCerts, domain.MaintenanceBackup, domain.MaintenanceEtcd}

// TestFailedMaintenanceLetsGoOfTheCluster: a backup, a certificate renewal or a defragmentation that
// cannot succeed must cost the cluster nothing else. It used to keep the cluster in its phase, where no
// change, no health check and no repair could reach it.
func TestFailedMaintenanceLetsGoOfTheCluster(t *testing.T) {
	ctx := context.Background()
	for _, kind := range maintenanceKinds {
		t.Run(string(kind), func(t *testing.T) {
			r, st, cfg, id := maintained(t, kind)
			cfg.down = true

			// Far more ticks than an attempt takes: it is made once, then left alone.
			for range 20 {
				r.reconcileAll(ctx)
			}
			c, _ := st.GetCluster(id)
			if c.Phase != domain.PhaseReady || cfg.attempts[kind] != 1 {
				t.Fatalf("phase %s after %d attempts, want Ready after 1", c.Phase, cfg.attempts[kind])
			}
			if got := c.MaintenanceRetries[kind].Failures; got != 1 {
				t.Fatalf("recorded %d failures, want 1", got)
			}

			// The user's change goes through although the maintenance still cannot.
			c.Generation++
			if err := st.UpdateCluster(c); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				r.reconcileAll(ctx)
			}
			if c, _ = st.GetCluster(id); c.Phase != domain.PhaseReady || c.ObservedGeneration != c.Generation {
				t.Fatalf("a change got stuck at %s, generation %d of %d", c.Phase, c.ObservedGeneration, c.Generation)
			}

			// Health is checked again, and with it automatic repair.
			r.Health = health.NewFake()
			r.CheckHealth(ctx)
			if snap, err := st.GetHealth(id); err != nil || snap == nil {
				t.Fatalf("no health snapshot: %v", err)
			}
			if !c.RepairDue(domain.RepairPolicy{Enabled: true, ObserveInterval: time.Minute}, time.Now()) {
				t.Fatal("automatic repair cannot look at the cluster")
			}

			// The next attempt comes by itself, and a second failure is counted on top of the first.
			passTheWait(t, st, id, kind)
			for range 20 {
				r.reconcileAll(ctx)
			}
			c, _ = st.GetCluster(id)
			if c.Phase != domain.PhaseReady || cfg.attempts[kind] != 2 || c.MaintenanceRetries[kind].Failures != 2 {
				t.Fatalf("phase %s, %d attempts, retries %+v, want Ready after a second failure", c.Phase, cfg.attempts[kind], c.MaintenanceRetries)
			}

			// Once it succeeds nothing of this is left, and it is not run again.
			cfg.down = false
			passTheWait(t, st, id, kind)
			for range 20 {
				r.reconcileAll(ctx)
			}
			c, _ = st.GetCluster(id)
			if c.Phase != domain.PhaseReady || cfg.attempts[kind] != 3 || len(c.MaintenanceRetries) != 0 {
				t.Fatalf("phase %s, %d attempts, retries %+v, want one success and a clean slate", c.Phase, cfg.attempts[kind], c.MaintenanceRetries)
			}
		})
	}
}

// TestFailedLookIsPacedToo: looking whether maintenance is needed fails for the same reasons as doing
// it, and is held back the same way instead of parking the cluster's one job.
func TestFailedLookIsPacedToo(t *testing.T) {
	r, st, cfg, id := maintained(t, domain.MaintenanceEtcd)
	cfg.down, cfg.blind = true, true
	c, _ := st.GetCluster(id)
	if err := r.reconcileOne(context.Background(), c); err != nil {
		t.Fatalf("a failed look failed the reconcile step: %v", err)
	}
	for range 20 {
		r.reconcileAll(context.Background())
	}
	c, _ = st.GetCluster(id)
	if c.Phase != domain.PhaseReady || cfg.attempts[domain.MaintenanceEtcd] != 1 || c.MaintenanceRetries[domain.MaintenanceEtcd].Failures != 1 {
		t.Fatalf("phase %s, %d looks, retries %+v, want Ready after one", c.Phase, cfg.attempts[domain.MaintenanceEtcd], c.MaintenanceRetries)
	}
}

// TestRetryThatIsNoLongerNeeded: an upgrade reissues the certificates by itself. The retry of a renewal
// that failed earlier then finds nothing to do, and must be dropped rather than come up on every tick.
func TestRetryThatIsNoLongerNeeded(t *testing.T) {
	r, st, cfg, id := maintained(t, domain.MaintenanceCerts)
	cfg.down = true
	for range 3 {
		r.reconcileAll(context.Background())
	}
	c, _ := st.GetCluster(id)
	fresh := time.Now().AddDate(1, 0, 0)
	c.CertNotAfter = &fresh
	if err := st.UpdateCluster(c); err != nil {
		t.Fatal(err)
	}
	passTheWait(t, st, id, domain.MaintenanceCerts)
	r.reconcileAll(context.Background())
	if c, _ = st.GetCluster(id); len(c.MaintenanceRetries) != 0 || cfg.attempts[domain.MaintenanceCerts] != 1 {
		t.Fatalf("retries %+v after %d attempts, want the stale one dropped", c.MaintenanceRetries, cfg.attempts[domain.MaintenanceCerts])
	}
	if due, _ := r.clustersNeedingWork(); len(due) != 0 {
		t.Fatalf("%d clusters still due", len(due))
	}
}

// TestStoppingWorkerKeepsMaintenancePhase: a step cut short by a deploy says nothing about the cluster,
// so it counts as no failure and the next worker carries on where this one was.
func TestStoppingWorkerKeepsMaintenancePhase(t *testing.T) {
	for _, kind := range maintenanceKinds {
		r, st, cfg, id := maintained(t, kind)
		r.reconcileAll(context.Background()) // Ready -> the maintenance phase
		c, _ := st.GetCluster(id)
		phase := c.Phase
		if phase == domain.PhaseReady {
			t.Fatalf("%s: the maintenance never started", kind)
		}
		cfg.down = true
		ctx, stop := context.WithCancel(context.Background())
		stop()
		if err := r.reconcileOne(ctx, c); err == nil {
			t.Errorf("%s: the interruption was swallowed", kind)
		}
		if c, _ = st.GetCluster(id); c.Phase != phase || len(c.MaintenanceRetries) != 0 {
			t.Errorf("%s: phase %s, retries %+v, want it left in %s", kind, c.Phase, c.MaintenanceRetries, phase)
		}
	}
}
