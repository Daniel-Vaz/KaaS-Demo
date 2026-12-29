package api

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Daniel-Vaz/KaaS-demo/internal/app"
	"github.com/Daniel-Vaz/KaaS-demo/internal/domain"
	"github.com/Daniel-Vaz/KaaS-demo/internal/kube"
	"github.com/Daniel-Vaz/KaaS-demo/internal/secrets"
	"github.com/Daniel-Vaz/KaaS-demo/internal/shell"
	"github.com/Daniel-Vaz/KaaS-demo/internal/store"
	"github.com/coder/websocket"
)

// oneShotTerm is a browser terminal whose user leaves at once. It keeps what it was sent.
type oneShotTerm struct{ screen, control strings.Builder }

func (*oneShotTerm) ReadMessage() (bool, []byte, error) { return false, nil, io.EOF }
func (o *oneShotTerm) WriteBinary(b []byte) error       { o.screen.Write(b); return nil }
func (o *oneShotTerm) WriteText(b []byte) error         { o.control.Write(b); return nil }
func (*oneShotTerm) Close() error                       { return nil }

// TestTerminalStaysOpenDuringBackup: the terminal opens on a Ready cluster and on one being backed up,
// and explains itself in a phase that can take the API server away.
func TestTerminalStaysOpenDuringBackup(t *testing.T) {
	box, err := secrets.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &app.App{Store: store.NewMemory(), Secrets: box, Kube: kube.NewFake(), Shell: shell.NewFake(), Log: log}
	s := NewServer(a, log)
	owner := &domain.User{ID: "u1", Username: "owner"}

	for phase, opens := range map[domain.Phase]bool{
		domain.PhaseReady:             true,
		domain.PhaseSnapshottingEtcd:  true,
		domain.PhaseInstallingAddons:  false,
		domain.PhaseUpgrading:         false,
		domain.PhaseRenewingCerts:     false,
		domain.PhaseDefragmentingEtcd: false,
		domain.PhaseRepairing:         false,
	} {
		c := &domain.Cluster{ID: "c-" + string(phase), Name: "demo", OwnerID: owner.ID, Phase: phase}
		if err := a.Store.CreateCluster(c); err != nil {
			t.Fatal(err)
		}
		sealed, err := box.Seal([]byte("kubeconfig"))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Store.SaveSecret(c.ID, domain.SecretKubeconfig, sealed); err != nil {
			t.Fatal(err)
		}

		term := &oneShotTerm{}
		status, reason := s.RunShellSession(context.Background(), owner, c, term)
		if opens && (status == websocket.StatusPolicyViolation || term.screen.Len() == 0) {
			t.Errorf("%s: the terminal did not open (%v %q, control %q)", phase, status, reason, term.control.String())
		}
		if !opens && (status != websocket.StatusPolicyViolation || !strings.Contains(term.control.String(), "not Ready")) {
			t.Errorf("%s: status %v, control %q, want a refusal that says why", phase, status, term.control.String())
		}
	}
}
