package provider

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuotaFlightDeduplicatesConcurrentCallers(t *testing.T) {
	var flight quotaFlight
	var calls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	refresh := func(context.Context) {
		calls.Add(1)
		started <- struct{}{}
		<-release
	}

	first := make(chan bool, 1)
	go func() {
		first <- flight.run(context.Background(), nil, time.Minute, refresh)
	}()
	<-started

	// A caller whose own context is already done joins the existing flight
	// rather than starting a second probe.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if ok := flight.run(canceled, nil, time.Minute, refresh); ok {
		t.Fatal("run with canceled context reported completion")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh calls after canceled joiner = %d, want 1", got)
	}

	close(release)
	if ok := <-first; !ok {
		t.Fatal("first caller did not observe flight completion")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh calls after completion = %d, want 1", got)
	}
	select {
	case <-started:
		t.Fatal("second refresh started")
	default:
	}
}

func TestQuotaFlightContinuesAfterCallerCancels(t *testing.T) {
	var flight quotaFlight
	started := make(chan struct{})
	release := make(chan struct{})
	probeDone := make(chan struct{})
	probeCtxErr := make(chan error, 1)
	var calls atomic.Int32

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan bool, 1)
	go func() {
		result <- flight.run(ctx, nil, time.Minute, func(probeCtx context.Context) {
			calls.Add(1)
			close(started)
			<-release
			probeCtxErr <- probeCtx.Err()
			close(probeDone)
		})
	}()
	<-started

	flight.mu.Lock()
	flightDone := flight.done
	flight.mu.Unlock()

	cancel()
	if ok := <-result; ok {
		t.Fatal("caller observed completion after its context was canceled")
	}
	select {
	case <-probeDone:
		t.Fatal("detached probe exited with the caller context")
	default:
	}

	close(release)
	<-flightDone
	if err := <-probeCtxErr; err != nil {
		t.Fatalf("detached probe context error = %v, want nil", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1", got)
	}

	// The flight slot is reusable after the detached probe completed.
	again := make(chan struct{})
	if ok := flight.run(context.Background(), nil, time.Minute, func(context.Context) {
		close(again)
	}); !ok {
		t.Fatal("follow-up run did not complete")
	}
	select {
	case <-again:
	default:
		t.Fatal("follow-up run did not start a new refresh")
	}
}

func TestQuotaFlightCancelsOnShutdown(t *testing.T) {
	var flight quotaFlight
	stop := make(chan struct{})
	started := make(chan struct{})
	probeCanceled := make(chan error, 1)
	result := make(chan bool, 1)

	go func() {
		result <- flight.run(context.Background(), stop, time.Minute, func(probeCtx context.Context) {
			close(started)
			<-probeCtx.Done()
			probeCanceled <- probeCtx.Err()
		})
	}()
	<-started
	close(stop)

	select {
	case err := <-probeCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("probe context error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not cancel the detached probe")
	}
	select {
	case <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after shutdown canceled the probe")
	}
}
