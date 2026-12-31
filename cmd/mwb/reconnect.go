package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/network"
)

type dialStarter func(stop <-chan struct{}) <-chan *network.Conn

// awaitConnection races active outbound retries against incoming connections
// for up to retryWindow. If the window expires without a connection, outbound
// retries stop and awaitConnection switches to passive listen-only mode until
// an incoming peer connects, reconnectCh triggers a fresh active retry window,
// or ctx is canceled.
func awaitConnection(
	ctx context.Context,
	retryWindow time.Duration,
	startOutbound dialStarter,
	incomingCh <-chan *network.Conn,
	reconnectCh <-chan struct{},
	onConnecting func(retryUntil time.Time),
	onListening func(),
) (conn *network.Conn, direction string, ok bool) {
	for {
		if retryWindow > 0 {
			connectStop := make(chan struct{})
			outgoingCh := startOutbound(connectStop)
			retryUntil := time.Now().Add(retryWindow)
			if onConnecting != nil {
				onConnecting(retryUntil)
			}

			timer := time.NewTimer(retryWindow)
			stopOutbound := func() {
				if connectStop != nil {
					close(connectStop)
					connectStop = nil
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}

			timedOut := false
			for !timedOut {
				select {
				case <-ctx.Done():
					stopOutbound()
					return nil, "", false
				case c, open := <-outgoingCh:
					if !open || c == nil {
						outgoingCh = nil
						continue
					}
					stopOutbound()
					return c, "outbound", true
				case c, open := <-incomingCh:
					if !open || c == nil {
						stopOutbound()
						return nil, "", false
					}
					stopOutbound()
					return c, "inbound", true
				case <-reconnectCh:
					// Refresh active retry window on explicit reconnect signal.
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					retryUntil = time.Now().Add(retryWindow)
					timer.Reset(retryWindow)
					if onConnecting != nil {
						onConnecting(retryUntil)
					}
					slog.Info("reconnect requested; resetting active retry window", "duration", retryWindow)
				case <-timer.C:
					stopOutbound()
					timedOut = true
				}
			}
		}

		// Passive listen-only mode: stop dialing and wait for the remote peer
		// to connect back, or for an explicit reconnect trigger (SIGUSR1).
		if onListening != nil {
			onListening()
		}
		slog.Info("active retry window expired; listening for incoming connections")

		select {
		case <-ctx.Done():
			return nil, "", false
		case c, open := <-incomingCh:
			if !open || c == nil {
				return nil, "", false
			}
			return c, "inbound", true
		case <-reconnectCh:
			slog.Info("reconnect requested; restarting active retry window", "duration", retryWindow)
			if retryWindow <= 0 {
				// Nothing to actively dial when retryWindow is disabled; keep listening.
				continue
			}
		}
	}
}
