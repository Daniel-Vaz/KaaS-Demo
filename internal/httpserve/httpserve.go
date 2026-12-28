// Package httpserve runs the platform's HTTP listeners and takes them down without cutting off the
// requests they are in the middle of. The API, the shell sandbox and the node-SSH sandbox all use it.
package httpserve

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// drainGrace is how long requests in flight get to finish once a stop is asked for. It has to fit
// inside the shortest stop timeout these processes run under, which is Podman's default of 10s. One
// open portal tab uses all of it, because its event stream is a request that never ends by itself.
var drainGrace = 5 * time.Second

// Run serves until ctx ends, then stops accepting connections, waits for the requests in flight and
// returns nil. WebSocket sessions (the terminals) are not waited for: they only end when their user
// closes them.
func Run(ctx context.Context, srv *http.Server) error {
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		deadline, cancel := context.WithTimeout(context.Background(), drainGrace)
		defer cancel()
		if err := srv.Shutdown(deadline); err != nil {
			_ = srv.Close()
		}
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// ListenAndServe returns as soon as the shutdown STARTS; returning with it would end the process
	// under the very requests it is waiting for.
	<-drained
	return nil
}
