package provider

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var errACPWriteTimeout = errors.New("acp: agent stopped reading its input; restarting it")

func (o *ACPProvider) writeTimeout() time.Duration {
	if o.cfg.WriteTimeout > 0 {
		return o.cfg.WriteTimeout
	}
	return defaultACPWriteTimeout
}

func (o *ACPProvider) drainWait() time.Duration {
	if o.cfg.DrainWait > 0 {
		return o.cfg.DrainWait
	}
	return defaultACPDrainWait
}

// startDrain keeps a released turn's subscription and pending prompt alive
// until the agent answers that prompt (or its process ends), discarding the
// late updates so they cannot reach the session's next turn.
func (o *ACPProvider) startDrain(sessionID, promptKey string, responses <-chan acpResponse, updates <-chan acpEnvelope, unsubscribe func(), procDone <-chan struct{}) {
	drained := make(chan struct{})
	o.mu.Lock()
	o.draining[sessionID] = drained
	o.mu.Unlock()
	o.markSessionBusy(sessionID)
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		defer func() {
			o.removePending(promptKey)
			unsubscribe()
			o.mu.Lock()
			if o.draining[sessionID] == drained {
				delete(o.draining, sessionID)
			}
			o.mu.Unlock()
			o.releaseSession(sessionID)
			close(drained)
		}()
		for {
			select {
			case <-updates:
			case <-responses:
				return
			case <-procDone:
				return
			case <-o.closedCh:
				return
			}
		}
	}()
}

// awaitDrain blocks a new turn until the session's previous, released turn
// is really over. An agent that still has not answered after DrainWait is
// wedged: its process is killed (which ends the drain) and the caller
// restarts it.
func (o *ACPProvider) awaitDrain(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	o.mu.Lock()
	drained := o.draining[sessionID]
	o.mu.Unlock()
	if drained == nil {
		return nil
	}
	timer := time.NewTimer(o.drainWait())
	defer timer.Stop()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-o.closedCh:
		return errProviderClosed
	case <-timer.C:
	}
	o.killWedged()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-o.closedCh:
		return errProviderClosed
	}
}

// killWedged kills the current agent process. Its read loop then reports the
// exit, which fails pending requests, closes procDone and ends every drain.
func (o *ACPProvider) killWedged() {
	o.mu.Lock()
	transport := o.transport
	o.mu.Unlock()
	killTransport(transport)
}

// writeMessageCtx writes one JSON-RPC record. The write is bounded by the
// write timeout (the agent is killed past it) and the caller may stop
// waiting when ctx ends; writeMu stays held until the write really returns
// so records never interleave.
func (o *ACPProvider) writeMessageCtx(ctx context.Context, value any) error {
	return o.writeTransport(ctx, nil, value)
}

// errStaleTransport drops a write meant for an agent process that is gone.
var errStaleTransport = errors.New("acp: agent process was restarted; dropping stale reply")

// writeTransport is writeMessageCtx pinned to want: when want is not nil and
// no longer the current process, nothing is written.
func (o *ACPProvider) writeTransport(ctx context.Context, want *ACPTransport, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	o.mu.Lock()
	transport := o.transport
	o.mu.Unlock()
	if want != nil && transport != want {
		return errStaleTransport
	}
	if transport == nil || transport.Stdin == nil {
		return errNoProcess
	}

	o.writeMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := transport.Stdin.Write(data)
		done <- err
	}()
	timer := time.NewTimer(o.writeTimeout())
	finish := func() error {
		select {
		case err := <-done:
			return err
		case <-timer.C:
			killTransport(transport)
			<-done
			return errACPWriteTimeout
		}
	}
	select {
	case err := <-done:
		timer.Stop()
		o.writeMu.Unlock()
		return err
	case <-ctx.Done():
		go func() {
			_ = finish()
			timer.Stop()
			o.writeMu.Unlock()
		}()
		return ctx.Err()
	case <-timer.C:
		killTransport(transport)
		<-done
		o.writeMu.Unlock()
		return errACPWriteTimeout
	}
}
