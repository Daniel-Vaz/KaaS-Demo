package postgres

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestConnectAttemptsAreBounded(t *testing.T) {
	for dsn, want := range map[string]time.Duration{
		"postgres://kaas:kaas@db:5432/kaas":                   connectTimeout,
		"postgres://kaas:kaas@db:5432/kaas?connect_timeout=3": 3 * time.Second,
	} {
		cfg, err := poolConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ConnConfig.ConnectTimeout; got != want {
			t.Errorf("%s: an attempt may take %s, want %s", dsn, got, want)
		}
	}
}

// TestLostConnectionAttemptIsRetried: the first connection of a new pod can get lost on the way. The
// server here never answers the first one and serves the second.
func TestLostConnectionAttemptIsRetried(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		lost, err := l.Accept()
		if err != nil {
			return
		}
		defer lost.Close()
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		answerPings(conn)
	}()

	cfg, err := poolConfig("postgres://kaas@" + l.Addr().String() + "/kaas?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pingWithRetry(context.Background(), pool, 10*time.Second); err != nil {
		t.Fatalf("the second attempt should have connected: %v", err)
	}
}

// answerPings speaks just enough of the protocol for a client to connect and ping.
func answerPings(conn net.Conn) {
	b := pgproto3.NewBackend(conn, conn)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for b.Flush() == nil {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.Query); ok {
			b.Send(&pgproto3.EmptyQueryResponse{})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		}
	}
}
