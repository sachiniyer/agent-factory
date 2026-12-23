package daemon

import "context"

// stopContext is a context done when stop closes, so work the daemon starts
// with it (a move recovery's or an archive's delete_cmd, an update, an
// external pause) ends with the daemon rather than outliving it or running out
// the stop's join.
func stopContext(stop <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}
