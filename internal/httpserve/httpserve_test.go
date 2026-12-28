package httpserve

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// serve starts Run on a free port and returns its address, the stop function and Run's result.
func serve(t *testing.T, h http.HandlerFunc) (addr string, stop context.CancelFunc, result <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	listening, done := make(chan string, 1), make(chan error, 1)
	srv := &http.Server{Addr: "127.0.0.1:0", Handler: h, BaseContext: func(l net.Listener) context.Context {
		listening <- l.Addr().String()
		return context.Background()
	}}
	go func() { done <- Run(ctx, srv) }()
	return <-listening, cancel, done
}

func TestRunFinishesRequestsInFlight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	addr, stop, result := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "answered")
	})
	body := make(chan string, 1)
	go func() {
		res, err := http.Get("http://" + addr)
		if err != nil {
			body <- err.Error()
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		body <- string(b)
	}()
	<-entered
	stop()
	select {
	case err := <-result:
		t.Fatalf("Run returned (%v) with a request still in flight", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if got := <-body; got != "answered" {
		t.Errorf("the request in flight got %q", got)
	}
	if err := <-result; err != nil {
		t.Errorf("Run = %v, want a clean stop", err)
	}
}

// An open portal tab holds an event stream that never ends by itself.
func TestRunCutsOffEndlessRequests(t *testing.T) {
	defer func(d time.Duration) { drainGrace = d }(drainGrace)
	drainGrace = 100 * time.Millisecond

	entered := make(chan struct{})
	addr, stop, result := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	})
	go func() {
		if res, err := http.Get("http://" + addr); err == nil {
			res.Body.Close()
		}
	}()
	<-entered
	stop()
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("Run = %v, want a clean stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an endless request held the stop up")
	}
}

func TestRunReportsAListenFailure(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := Run(context.Background(), &http.Server{Addr: l.Addr().String()}); err == nil {
		t.Fatal("Run on a taken port must fail")
	}
}
