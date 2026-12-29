package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/audit"
	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/kube"
	"github.com/Daniel-Vaz/KaaS-demo/internal/monitoring"
	"github.com/Daniel-Vaz/KaaS-demo/internal/secrets"
	"github.com/Daniel-Vaz/KaaS-demo/internal/security"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store"
	"github.com/Daniel-Vaz/KaaS-demo/internal/tunnel"
	"github.com/Daniel-Vaz/KaaS-demo/internal/vault"
)

// everyPhase lists all the phases with whether a cluster in it can be used from the portal. A new
// phase belongs here, so that it is decided on purpose rather than by whatever Serving defaults to.
var everyPhase = map[domain.Phase]bool{
	domain.PhasePending:           false,
	domain.PhaseProvisioningInfra: false,
	domain.PhaseInfraReady:        false,
	domain.PhaseControlPlaneReady: false,
	domain.PhaseWorkersReady:      false,
	domain.PhaseInstallingAddons:  false,
	domain.PhaseReady:             true,
	domain.PhaseUpdating:          false,
	domain.PhaseUpgrading:         false,
	domain.PhaseRenewingCerts:     false,
	domain.PhaseDefragmentingEtcd: false,
	domain.PhaseSnapshottingEtcd:  true, // an online backup stops nothing
	domain.PhaseRepairing:         false,
	domain.PhaseDeleting:          false,
	domain.PhaseDeleted:           false,
	domain.PhaseFailed:            false,
}

func newServingApp(t *testing.T) (*App, *domain.User) {
	t.Helper()
	box, err := secrets.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &App{
		Store: store.NewMemory(), Catalog: upgradeChainCatalog(t), Secrets: box, Log: log,
		Kube: kube.NewFake(), Monitor: monitoring.NewFake(), Security: security.NewFake(),
		Audit: audit.NewFake(), Tunnel: tunnel.NewFake(), Vault: vault.NewFake(log),
	}
	return a, &domain.User{ID: "u1", Username: "owner"}
}

func addServingCluster(t *testing.T, a *App, owner *domain.User, phase domain.Phase) *domain.Cluster {
	t.Helper()
	c := readyCluster("c-"+string(phase), "2025.1", "ubuntu-22.04", 1)
	c.OwnerID, c.Phase, c.VaultWired = owner.ID, phase, true
	c.Addons = append(c.Addons,
		domain.Addon{Name: monitoring.AddonName, Phase: "installed"},
		domain.Addon{Name: security.AddonName, Phase: "installed"})
	if err := a.Store.CreateCluster(c); err != nil {
		t.Fatal(err)
	}
	sealed, err := a.Secrets.Seal([]byte("kubeconfig"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SaveSecret(c.ID, domain.SecretKubeconfig, sealed); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestLivePagesFollowServing opens every kind of live page in every phase. A periodic backup must not
// close them - it stops nothing on the cluster and used to blank the portal for its whole duration -
// while a phase that can interrupt the control plane still answers "not Ready" rather than failing
// halfway through.
func TestLivePagesFollowServing(t *testing.T) {
	ctx := context.Background()
	a, owner := newServingApp(t)

	for phase, serving := range everyPhase {
		c := addServingCluster(t, a, owner, phase)
		pages := map[string]func() error{
			"workloads":  func() error { _, err := a.Workloads(ctx, owner, c.ID, ""); return err },
			"storage":    func() error { _, err := a.PVCs(ctx, owner, c.ID, ""); return err },
			"networking": func() error { _, err := a.NetworkOverview(ctx, owner, c.ID); return err },
			"configmaps": func() error { _, err := a.ConfigMaps(ctx, owner, c.ID, ""); return err },
			"secrets":    func() error { _, err := a.ClusterSecrets(ctx, owner, c.ID, ""); return err },
			"vault":      func() error { _, err := a.VaultSession(ctx, owner, c.ID); return err },
			"monitoring": func() error { _, err := a.Monitoring(ctx, owner, c.ID, "overview", "15m"); return err },
			"security":   func() error { _, err := a.SecurityOverview(ctx, owner, c.ID); return err },
			"audit":      func() error { _, err := a.AuditEvents(ctx, owner, c.ID, audit.Query{}); return err },
			"grafana": func() error {
				return a.ServeTunnel(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), owner, c.ID, "grafana")
			},
			// Scaling is a change, but to a workload INSIDE the cluster and with the user's own
			// credential, so it follows the page it sits on.
			"scale": func() error {
				ws, err := a.Kube.Workloads(ctx, c, nil, "")
				if err != nil || len(ws) == 0 {
					t.Fatalf("no workload to scale: %v", err)
				}
				for _, w := range ws {
					if w.Kind == kube.KindDeployment {
						return a.ScaleWorkload(ctx, owner, c.ID, kube.WorkloadRef{Kind: w.Kind, Namespace: w.Namespace, Name: w.Name}, 2)
					}
				}
				t.Fatal("no deployment to scale")
				return nil
			},
		}
		for name, open := range pages {
			err := open()
			if serving && err != nil {
				t.Errorf("%s while %s: %v, want it to work", name, phase, err)
			}
			if !serving && !errors.Is(err, ErrClusterNotReady) {
				t.Errorf("%s while %s: err = %v, want ErrClusterNotReady", name, phase, err)
			}
		}
	}
}

// TestChangesWaitForTheBackup: only the live pages stay open. Whatever changes the cluster itself
// still asks for Ready - the snapshot step would drop its own result if the generation moved under it.
func TestChangesWaitForTheBackup(t *testing.T) {
	a, owner := newServingApp(t)
	c := addServingCluster(t, a, owner, domain.PhaseSnapshottingEtcd)

	_, upgrade := a.PromoteCluster(owner, c.ID, "2025.2")
	_, values := a.SetClusterAddonValues(owner, c.ID, monitoring.AddonName, "a: 1")
	_, disk := a.AddNodeDisk(owner, c.ID, AddNodeDiskRequest{VMName: "w-0", Name: "data", SizeGB: 10})
	for what, err := range map[string]error{"an upgrade": upgrade, "an add-on values edit": values, "a new disk": disk} {
		if err == nil || !strings.Contains(err.Error(), string(domain.PhaseSnapshottingEtcd)) {
			t.Errorf("%s during a backup: err = %v, want a refusal naming the phase", what, err)
		}
	}
	if got, _ := a.Store.GetCluster(c.ID); got.Generation != c.Generation {
		t.Errorf("generation moved from %d to %d", c.Generation, got.Generation)
	}
}
