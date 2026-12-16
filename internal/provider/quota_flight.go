package provider

import (
	"context"
	"log"
	"sync"
	"time"
)

// quotaFlight shares one in-flight quota refresh between concurrent callers
// and detaches it from their contexts. A cold probe (spawning `agy usage`, or a
// Codex app-server after the idle reaper closed the warm one) can outlast a
// usage request's deadline; cancelling it with the request killed the probe
// before it ever cached an answer, so every later poll timed out the same way.
// The probe instead runs to its own timeout and the caller that gave up still
// finds the result cached on its next poll.
type quotaFlight struct {
	mu   sync.Mutex
	done chan struct{}
}

// run starts refresh unless one is already in flight, then waits for it or for
// ctx. It reports whether the refresh finished before ctx ended. stop (may be
// nil) cancels the refresh when the provider shuts down.
func (f *quotaFlight) run(ctx context.Context, stop <-chan struct{}, timeout time.Duration, refresh func(context.Context)) bool {
	f.mu.Lock()
	done := f.done
	if done == nil {
		done = make(chan struct{})
		f.done = done
		go func() {
			probeCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("quota probe: panic: %v", rec)
				}
				cancel()
				f.mu.Lock()
				f.done = nil
				f.mu.Unlock()
				close(done)
			}()
			if stop != nil {
				select {
				case <-stop:
					cancel()
				default:
					go func() {
						select {
						case <-stop:
							cancel()
						case <-probeCtx.Done():
						}
					}()
				}
			}
			refresh(probeCtx)
		}()
	}
	f.mu.Unlock()

	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}
