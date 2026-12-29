package postgres

import (
	"context"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store"
	"github.com/jackc/pgx/v5"
)

// TestMaintenanceScansMatchMemory: the maintenance scans are written twice, as SQL here and as Go for
// the in-memory store, and every other test only sees the Go one. Both must pick the same clusters.
//
// It needs a real database: KAAS_TEST_DATABASE_URL names a throwaway one.
func TestMaintenanceScansMatchMemory(t *testing.T) {
	dsn := os.Getenv("KAAS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set KAAS_TEST_DATABASE_URL to a throwaway Postgres database to run this")
	}
	pg, err := New(context.Background(), ownDatabase(t, dsn), "../../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)
	mem := store.NewMemory()

	now := time.Now()
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	fixtures := map[string]func(*domain.Cluster){
		"never": func(*domain.Cluster) {},
		"fresh": func(c *domain.Cluster) {
			c.EtcdSnapshotAt, c.CertNotAfter, c.Etcd = at(-time.Hour), at(90*24*time.Hour), etcdSeen(*at(-time.Hour))
		},
		"old": func(c *domain.Cluster) {
			c.EtcdSnapshotAt, c.CertNotAfter, c.Etcd = at(-7*time.Hour), at(24*time.Hour), etcdSeen(*at(-7 * time.Hour))
		},
		"updating":  func(c *domain.Cluster) { c.Phase = domain.PhaseUpdating },
		"changed":   func(c *domain.Cluster) { c.Generation = 2 },
		"unhealthy": func(c *domain.Cluster) { c.Phase = domain.PhaseFailed },
	}
	// Every one of them once more with a failed attempt behind it: held back, or up again.
	for name, set := range map[string]time.Duration{"held": time.Hour, "up": -time.Second} {
		for _, base := range []string{"never", "fresh", "old", "updating", "changed"} {
			fixture := fixtures[base]
			fixtures[base+"-"+name] = func(c *domain.Cluster) {
				fixture(c)
				c.MaintenanceRetries = map[domain.MaintenanceKind]domain.MaintenanceRetry{}
				for _, k := range []domain.MaintenanceKind{domain.MaintenanceCerts, domain.MaintenanceBackup, domain.MaintenanceEtcd} {
					c.MaintenanceRetries[k] = domain.MaintenanceRetry{Failures: 2, At: now.Add(set)}
				}
			}
		}
	}
	// And one where only the backup failed: the other two must not notice.
	fixtures["old-backup-held"] = func(c *domain.Cluster) {
		fixtures["old"](c)
		c.MaintenanceFailed(domain.MaintenanceBackup, now)
	}
	for name, set := range fixtures {
		c := &domain.Cluster{
			ID: name, Name: name, K8sVersion: "1.36.2", Size: "small", CNI: "cilium",
			Provider: domain.ProviderVSphere, Phase: domain.PhaseReady, Generation: 1, ObservedGeneration: 1, CreatedAt: now,
		}
		set(c)
		if err := pg.CreateCluster(c); err != nil {
			t.Fatal(err)
		}
		if err := mem.CreateCluster(c); err != nil {
			t.Fatal(err)
		}
	}

	pick := func(clusters []*domain.Cluster, err error) []string {
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, c := range clusters {
			names = append(names, c.ID)
		}
		slices.Sort(names)
		return names
	}
	for name, scan := range map[string]func(store.Store) ([]*domain.Cluster, error){
		"certs": func(s store.Store) ([]*domain.Cluster, error) {
			return s.ClustersDueCertRenewal(now.Add(30 * 24 * time.Hour))
		},
		"backup": func(s store.Store) ([]*domain.Cluster, error) {
			return s.ClustersDueEtcdSnapshot(now.Add(-6 * time.Hour))
		},
		"etcd": func(s store.Store) ([]*domain.Cluster, error) {
			return s.ClustersDueEtcdMaintenance(now.Add(-6 * time.Hour))
		},
	} {
		got, want := pick(scan(pg)), pick(scan(mem))
		if !slices.Equal(got, want) {
			t.Errorf("%s: Postgres picks %v, memory %v", name, got, want)
		}
		expect := []string{"fresh-up", "never", "never-up", "old", "old-backup-held", "old-up"}
		if name == "backup" {
			expect = []string{"fresh-up", "never", "never-up", "old", "old-up"}
		}
		if !slices.Equal(want, expect) {
			t.Errorf("%s: picked %v, want %v", name, want, expect)
		}
	}

	// The record survives both ways of writing a cluster, and clearing it leaves nothing behind.
	c, err := pg.GetCluster("old-held")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.MaintenanceRetries[domain.MaintenanceEtcd]; got.Failures != 2 || got.At.Sub(now.Add(time.Hour)).Abs() > time.Millisecond {
		t.Fatalf("read back %+v", c.MaintenanceRetries)
	}
	for write, update := range map[string]func(*domain.Cluster) error{"plain": pg.UpdateCluster, "guarded": pg.UpdateClusterUnlessSuperseded} {
		c.MaintenanceFailed(domain.MaintenanceBackup, now)
		want := c.MaintenanceRetries[domain.MaintenanceBackup].Failures
		if err := update(c); err != nil {
			t.Fatal(err)
		}
		if c, err = pg.GetCluster(c.ID); err != nil || c.MaintenanceRetries[domain.MaintenanceBackup].Failures != want {
			t.Fatalf("%s update kept %+v (%v), want %d failures", write, c.MaintenanceRetries, err, want)
		}
		clear := *c
		clear.MaintenanceRetries = nil
		if err := update(&clear); err != nil {
			t.Fatal(err)
		}
		if got, err := pg.GetCluster(c.ID); err != nil || got.MaintenanceRetries != nil {
			t.Fatalf("%s update left %+v behind (%v)", write, got.MaintenanceRetries, err)
		}
	}
}

// ownDatabase creates an empty database on the server dsn names and drops it afterwards. Tests of other
// packages run at the same time, and their workers would reconcile this test's clusters under it.
func ownDatabase(t *testing.T, dsn string) string {
	t.Helper()
	ctx := context.Background()
	server, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(ctx) })
	name := "due_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := server.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = server.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

func etcdSeen(at time.Time) *domain.EtcdStatus {
	return &domain.EtcdStatus{DBBytes: 1, QuotaBytes: 2, Members: 1, ObservedAt: at}
}
