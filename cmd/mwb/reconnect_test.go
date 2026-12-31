package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/network"
)

func TestAwaitConnectionTransitionsToListenThenAcceptsInbound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var outboundStopped atomic.Bool
	listeningCh := make(chan struct{}, 1)
	incomingCh := make(chan *network.Conn, 1)
	reconnectCh := make(chan struct{}, 1)

	startOutbound := func(stop <-chan struct{}) <-chan *network.Conn {
		ch := make(chan *network.Conn)
		go func() {
			<-stop
			outboundStopped.Store(true)
			close(ch)
		}()
		return ch
	}

	want := &network.Conn{RemoteName: "KRISH-LAPTOP"}
	go func() {
		<-listeningCh
		incomingCh <- want
	}()

	conn, dir, ok := awaitConnection(
		ctx,
		30*time.Millisecond,
		startOutbound,
		incomingCh,
		reconnectCh,
		nil,
		func() { listeningCh <- struct{}{} },
	)
	if !ok {
		t.Fatal("expected inbound connection after entering listen mode")
	}
	if dir != "inbound" || conn != want {
		t.Fatalf("got (%p, %q), want (%p, inbound)", conn, dir, want)
	}
	if !outboundStopped.Load() {
		t.Fatal("expected outbound retry goroutine to be stopped before entering listen mode")
	}
}

func TestAwaitConnectionReconnectTriggerRestartsActiveRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	listeningCh := make(chan struct{}, 2)
	incomingCh := make(chan *network.Conn)
	reconnectCh := make(chan struct{}, 1)
	want := &network.Conn{RemoteName: "KRISH-LAPTOP"}

	startOutbound := func(stop <-chan struct{}) <-chan *network.Conn {
		attempt := dials.Add(1)
		ch := make(chan *network.Conn)
		go func() {
			defer close(ch)
			if attempt == 2 {
				select {
				case ch <- want:
				case <-stop:
				}
				return
			}
			<-stop
		}()
		return ch
	}

	go func() {
		<-listeningCh
		reconnectCh <- struct{}{}
	}()

	conn, dir, ok := awaitConnection(
		ctx,
		30*time.Millisecond,
		startOutbound,
		incomingCh,
		reconnectCh,
		nil,
		func() { listeningCh <- struct{}{} },
	)
	if !ok {
		t.Fatal("expected outbound connection after reconnect trigger")
	}
	if dir != "outbound" || conn != want {
		t.Fatalf("got (%p, %q), want (%p, outbound)", conn, dir, want)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("outbound starts = %d, want 2", got)
	}
}

func TestAwaitConnectionExitsOnContextCancelInListenMode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	listeningCh := make(chan struct{}, 1)
	incomingCh := make(chan *network.Conn)
	reconnectCh := make(chan struct{})

	startOutbound := func(stop <-chan struct{}) <-chan *network.Conn {
		ch := make(chan *network.Conn)
		go func() {
			<-stop
			close(ch)
		}()
		return ch
	}

	go func() {
		<-listeningCh
		cancel()
	}()

	conn, _, ok := awaitConnection(
		ctx,
		20*time.Millisecond,
		startOutbound,
		incomingCh,
		reconnectCh,
		nil,
		func() { listeningCh <- struct{}{} },
	)
	if ok || conn != nil {
		t.Fatalf("expected clean exit on cancel, got (%v, %v)", conn, ok)
	}
}
