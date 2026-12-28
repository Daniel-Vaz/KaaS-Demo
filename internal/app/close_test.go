package app

import (
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/Daniel-Vaz/KaaS-demo/internal/store/postgres"
)

// TestCloseReturns: a process that is told to stop has to be gone before its container's stop timeout,
// or it is killed. With a real database, closing used to wait forever for the connection that the event
// relay listens on.
//
// It needs a real one: KAAS_TEST_DATABASE_URL names a throwaway Postgres database.
func TestCloseReturns(t *testing.T) {
	dsn := os.Getenv("KAAS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set KAAS_TEST_DATABASE_URL to a throwaway Postgres database to run this")
	}
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("KAAS_MIGRATIONS_DIR", "../../migrations")
	a, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	pool := a.Store.(*postgres.Store).Pool()
	for i := 0; pool.Stat().AcquiredConns() == 0; i++ { // the relay connects in the background
		if i == 500 {
			t.Fatal("the event relay never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}

	closed := make(chan struct{})
	go func() {
		a.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close is still waiting after 10s")
	}
}
