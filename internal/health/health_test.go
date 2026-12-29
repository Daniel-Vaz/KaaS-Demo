package health

import (
	"strings"
	"testing"
	"time"

	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
)

// TestBackupCheck: backups that keep failing are reported within minutes, also on a cluster that never
// had one, while a single failure is not worth a warning.
func TestBackupCheck(t *testing.T) {
	policy := domain.EtcdSnapshotPolicy{Enabled: true, Interval: 6 * time.Hour}
	ago := func(d time.Duration) *time.Time { at := time.Now().Add(-d); return &at }

	for _, tc := range []struct {
		name     string
		last     *time.Time
		failures int
		want     domain.HealthStatus
		says     string
	}{
		{"new cluster", nil, 0, domain.HealthUnknown, "no control-plane backup taken yet"},
		{"new cluster, one failure", nil, 1, domain.HealthUnknown, "no control-plane backup taken yet"},
		{"never succeeded", nil, 3, domain.HealthDegraded, "the last 3 attempts failed"},
		{"fresh", ago(time.Hour), 0, domain.HealthHealthy, "taken 1h ago"},
		{"a blip", ago(6 * time.Hour), 2, domain.HealthHealthy, "taken 6h ago"},
		{"failing", ago(7 * time.Hour), 4, domain.HealthDegraded, "the last 4 control-plane backups failed"},
		{"stale", ago(13 * time.Hour), 0, domain.HealthDegraded, "past the 6h cadence"},
	} {
		c := &domain.Cluster{EtcdSnapshotAt: tc.last}
		for range tc.failures {
			c.MaintenanceFailed(domain.MaintenanceBackup, time.Now())
		}
		got := BackupCheck(c, policy)
		if got.Status != tc.want || !strings.Contains(got.Summary, tc.says) {
			t.Errorf("%s: %s %q, want %s saying %q", tc.name, got.Status, got.Summary, tc.want, tc.says)
		}
	}
}
