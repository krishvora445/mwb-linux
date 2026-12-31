// cmd/mwb/main.go
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/capture"
	"github.com/lucky-verma/mwb-linux/internal/clipboard"
	"github.com/lucky-verma/mwb-linux/internal/config"
	"github.com/lucky-verma/mwb-linux/internal/filetransfer"
	"github.com/lucky-verma/mwb-linux/internal/input"
	"github.com/lucky-verma/mwb-linux/internal/network"
	"github.com/lucky-verma/mwb-linux/internal/selfupdate"
)

// version is stamped at release time via -ldflags "-X main.version=...".
// Builds made outside the release pipeline report "dev".
var version = "dev"

// fileDialTimeout bounds connection setup for an outbound file copy. It matches
// the control connection's dial timeout: the file channel reaches the same
// peer on its adjacent clipboard port, so a reachable peer answers promptly.
const fileDialTimeout = 10 * time.Second

// runSubcommand handles the verb form (`mwb update`, `mwb version`) and reports
// whether it consumed the invocation. Subcommands are dispatched before
// flag.Parse so they can own their own flag set.
func runSubcommand() bool {
	if len(os.Args) < 2 {
		return false
	}
	switch os.Args[1] {
	case "version", "--version", "-version":
		fmt.Println("mwb", version)
		return true

	case "update":
		fs := flag.NewFlagSet("update", flag.ExitOnError)
		checkOnly := fs.Bool("check", false, "report whether an update exists without installing it")
		force := fs.Bool("force", false, "reinstall even when already up to date")
		restart := fs.Bool("restart", false, "restart the running systemd user service after installing")
		_ = fs.Parse(os.Args[2:])

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		err := selfupdate.Run(ctx, selfupdate.Options{
			CurrentVersion: version,
			CheckOnly:      *checkOnly,
			Force:          *force,
			Restart:        *restart,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "update failed:", err)
			os.Exit(1)
		}
		return true
	}
	return false
}

func main() {
	if runSubcommand() {
		return
	}

	configPath := flag.String("config", "", "path to config.toml")
	debug := flag.Bool("debug", false, "enable debug logging")
	edgeSide := flag.String("edge", "", "screen edge to switch: left or right (overrides config)")
	bidirectional := flag.Bool("bidi", false, "enable bidirectional input (send local input to remote)")
	noClipboard := flag.Bool("no-clipboard", false, "disable clipboard sharing (overrides config)")
	retryTimeoutFlag := flag.Duration("retry-timeout", -1, "how long to actively retry outbound connections before switching to listen-only mode (overrides config, default 3m)")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	if *configPath == "" {
		home, _ := os.UserHomeDir()
		*configPath = filepath.Join(home, ".config", "mwb", "config.toml")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		fmt.Fprintf(os.Stderr, "\nCreate config at %s with:\n\n", *configPath)
		fmt.Fprintf(os.Stderr, "  host = \"192.168.1.100\"\n  key = \"YourSecurityKey\"\n  name = \"linux\"\n\n")
		os.Exit(1)
	}

	// Apply config defaults for flags not explicitly set on the command line.
	// This allows config.toml to set edge/bidi/retry_timeout without requiring CLI flags.
	if *edgeSide == "" {
		*edgeSide = cfg.Edge
	}
	if *edgeSide == "" {
		*edgeSide = "right" // final fallback
	}
	bidiEnabled := *bidirectional || cfg.BidiEnabled()
	retryWindow := cfg.RetryDuration()
	if *retryTimeoutFlag >= 0 {
		retryWindow = *retryTimeoutFlag
	}

	// Clipboard runs by default. Either config (clipboard = false) or the
	// --no-clipboard flag disables it; the flag wins over config.
	clipboardEnabled := cfg.ClipboardEnabled() && !*noClipboard
	keyboardLayout := input.ResolveKeyboardLayout(cfg.KeyboardLayout)

	// Pick the wire encryption scheme before any connection is attempted.
	network.SetAuthStream(cfg.AuthStreamEnabled())
	network.SetLegacyCrypto(cfg.LegacyCryptoEnabled())
	if cfg.AuthStreamEnabled() {
		slog.Info("using PowerToys MWB\\x01 authenticated stream encryption (AES-256-GCM)")
	} else if cfg.LegacyCryptoEnabled() {
		slog.Warn("legacy_crypto is set: using the stream encryption PowerToys used before 0.101")
	}

	slog.Debug("debug logging enabled")
	slog.Info("mwb starting",
		"host", cfg.Host,
		"port", cfg.MessagePort(),
		"name", cfg.Name,
		"bidirectional", bidiEnabled,
		"edge", *edgeSide,
		"retry_timeout", retryWindow,
		"clipboard", clipboardEnabled,
		"keyboard_layout", keyboardLayout,
	)

	mouse, err := input.CreateVirtualMouse("mwb-mouse")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating virtual mouse: %v\n", err)
		fmt.Fprintln(os.Stderr, "Setup required:")
		fmt.Fprintln(os.Stderr, "  1. sudo modprobe uinput")
		fmt.Fprintln(os.Stderr, "  2. echo 'uinput' | sudo tee /etc/modules-load.d/uinput.conf")
		fmt.Fprintln(os.Stderr, "  3. echo 'KERNEL==\"uinput\", GROUP=\"input\", MODE=\"0660\"' | sudo tee /etc/udev/rules.d/99-uinput.rules")
		fmt.Fprintln(os.Stderr, "  4. sudo udevadm control --reload-rules && sudo udevadm trigger /dev/uinput")
		fmt.Fprintln(os.Stderr, "  5. Ensure your user is in the 'input' group: sudo usermod -aG input $USER")
		fmt.Fprintln(os.Stderr, "Ensure your user is in the 'input' group: sudo usermod -aG input $USER")
		os.Exit(1)
	}
	defer func() { _ = mouse.Close() }()

	keyboard, err := input.CreateVirtualKeyboard("mwb-keyboard")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating virtual keyboard: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = keyboard.Close() }()

	slog.Info("virtual input devices created")

	handler := &network.Handler{
		Mouse:             mouse,
		Keyboard:          keyboard,
		InboundMultiplier: cfg.InboundMultiplier,
		KeyboardLayout:    keyboardLayout,
	}

	// File transfer runs on its own connection. A nil handler leaves inbound
	// file connections rejected and stops the clipboard from offering to send.
	var activeClip atomic.Pointer[clipboard.Manager]
	var activeMachineID atomic.Uint32
	var onFile network.InboundFile
	if cfg.FileTransferEnabled() {
		maxFile := cfg.MaxFileSize
		slog.Info("file transfer enabled", "mode", "clipboard staging", "max_bytes", filetransfer.EffectiveMaxSize(maxFile))
		onFile = func(c *network.Conn, push bool) {
			if !push {
				slog.Warn("peer opened a pull file channel, but no outbound clipboard was requested")
				return
			}
			clipMgr := activeClip.Load()
			if clipMgr == nil {
				slog.Warn("rejecting inbound clipboard payload: clipboard manager unavailable")
				return
			}
			_, err := clipMgr.HandleFileChannel(c.Reader(), maxFile)
			if err != nil {
				slog.Error("inbound file transfer failed", "err", err)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	usr1Ch := make(chan os.Signal, 1)
	signal.Notify(usr1Ch, syscall.SIGUSR1)

	reconnectCh := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-usr1Ch:
				select {
				case reconnectCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	status := newStatusWriter("", cfg.Host, *edgeSide, bidiEnabled)
	defer status.Clear()

	// Start TCP server to accept incoming connections from Windows MWB.
	// Only the configured host (cfg.Host) is accepted as an inbound peer.
	serverStop := make(chan struct{})
	incomingCh, err := network.ListenAndAccept(cfg.MessagePort(), cfg.Key, cfg.Name, cfg.Host, onFile, serverStop)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error starting listener: %v\n", err)
		fmt.Fprintln(os.Stderr, "Is another mwb instance already running?")
		os.Exit(1)
	}
	defer close(serverStop)

	// Inbound file transfers arrive on the clipboard port, not the control one.
	// MWB dials skClipboardServer for them, so a client that only listens on
	// the control port is never offered a file.
	if onFile != nil {
		if err := network.ListenFileChannel(cfg.ClipboardPort(), cfg.Key, cfg.Name, cfg.Host, activeMachineID.Load, onFile, serverStop); err != nil {
			slog.Error("inbound file transfers disabled", "port", cfg.ClipboardPort(), "err", err)
		}
	}

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.MessagePort()))
		startOutbound := func(stop <-chan struct{}) <-chan *network.Conn {
			slog.Info("connecting", "addr", addr, "retry_window", retryWindow)
			return network.ConnectWithRetry(
				addr,
				cfg.Key,
				cfg.Name,
				10*time.Second,
				2*time.Second,
				stop,
			)
		}

		var pendingConn *network.Conn
		for {
			var conn *network.Conn
			var dir string
			if pendingConn != nil {
				conn = pendingConn
				pendingConn = nil
				dir = "inbound"
			} else {
				var ok bool
				conn, dir, ok = awaitConnection(
					ctx,
					retryWindow,
					startOutbound,
					incomingCh,
					reconnectCh,
					status.SetConnecting,
					status.SetListening,
				)
				if !ok {
					return
				}
			}
			slog.Info("connected ("+dir+")", "remote", conn.RemoteName)
			status.SetConnected(conn.RemoteName)
			activeMachineID.Store(conn.MachineID)
			handler.OnBecameActive = nil
			handler.OnActivated = nil
			handler.OnReclaimed = nil
			handler.OnInboundMouse = nil

			// Start clipboard sharing on the auto-detected display unless disabled.
			var clipMgr *clipboard.Manager
			if clipboardEnabled {
				clipMgr = clipboard.NewManager(conn, capture.DetectDisplay())
				if cfg.FileTransferEnabled() {
					// A copied file is what the clipboard poll notices, but the
					// bytes travel over their own connection rather than the
					// clipboard packet stream.
					sender := network.FileSender{
						// The clipboard port, not addr: that one is the
						// control channel and MWB answers it with a Handshake.
						Addr:        net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.ClipboardPort())),
						SecurityKey: cfg.Key,
						MachineName: cfg.Name,
						MachineID:   conn.MachineID,
						MaxSize:     cfg.MaxFileSize,
						DialTimeout: fileDialTimeout,
					}
					clipMgr.OnFileCopy = func(paths []string) {
						if err := sender.Send(paths); err != nil {
							slog.Error("outbound file copy failed", "err", err)
						}
					}
				}
				handler.Clipboard = clipMgr
				activeClip.Store(clipMgr)
				clipMgr.Start()
				// PowerToys delays large/file clipboard retrieval until the cursor
				// switches to the receiving machine. Do the same on Linux instead
				// of downloading every Windows copy immediately.
				handler.OnBecameActive = clipMgr.HandleActivation
			}

			// Start bidirectional capture if enabled
			var cap *capture.Capturer
			if bidiEnabled {
				screen := capture.GetScreenSize()
				slog.Info("screen detected", "width", screen.Width, "height", screen.Height)

				cap = capture.New(conn, screen, *edgeSide)
				cap.OnOwnershipChanged = status.SetCursorLocal
				if clipMgr != nil {
					// Capturer can return the cursor locally when its virtual remote
					// position reaches the shared edge; no network activation packet
					// exists on that path, so it must notify the clipboard directly.
					cap.OnActivated = clipMgr.HandleActivation
				}
				// Wire remote screen dimensions from config so virtual cursor
				// coordinate mapping is correct for non-1080p Windows displays.
				cap.SetRemoteScreen(int32(cfg.RemoteWidth), int32(cfg.RemoteHeight))
				slog.Info("remote screen configured", "width", cfg.RemoteWidth, "height", cfg.RemoteHeight)
				// Cursor speed: the only acceleration knob lives here (Windows
				// applies none of its own), so honor the configured multiplier.
				cap.SetAccelMultiplier(cfg.AccelMultiplier)
				handler.ShouldReclaim = func(requestX, _ int32, _ int32) bool {
					return cap.AcceptsReclaim(requestX)
				}
				handler.ShouldActivate = cap.AcceptsActivation

				// Recenter at the configured edge before releasing input.
				handler.OnActivated = func() { cap.SetActive(true) }
				handler.OnReclaimed = func() { cap.SetActive(true) }
				handler.OnInboundMouse = cap.ReleaseForInboundMouse

				if err := cap.Run(); err != nil {
					slog.Error("capture start failed", "err", err)
				} else {
					slog.Info("bidirectional capture enabled", "edge", *edgeSide)
				}
			}

			// Interrupt the active receive loop on shutdown, explicit reconnect
			// (SIGUSR1), or when the peer opens a newer inbound socket (PowerToys
			// opens its own client socket after seeing us and routes traffic to
			// that newer MachineID, so adopting it avoids a dead duplicate socket).
			recvDone := make(chan struct{})
			watcherDone := make(chan struct{})
			go func() {
				defer close(watcherDone)
				select {
				case <-recvDone:
				case <-ctx.Done():
					_ = conn.Close()
				case <-reconnectCh:
					slog.Info("reconnect requested; cycling active connection")
					_ = conn.Close()
				case nextConn, open := <-incomingCh:
					if open && nextConn != nil {
						slog.Info("newer inbound connection established; switching to it", "remote", nextConn.RemoteName)
						pendingConn = nextConn
						_ = conn.CloseSilent()
					}
				}
			}()

			if err := network.ReceiveLoop(conn, handler); err != nil && ctx.Err() == nil {
				slog.Error("receive loop error", "err", err)
			}
			close(recvDone)
			<-watcherDone

			// Stop capture first — prevents in-flight SendPacket after conn.Close()
			if cap != nil {
				cap.Stop()
			}

			if clipMgr != nil {
				activeClip.CompareAndSwap(clipMgr, nil)
				clipMgr.Stop() // waits for goroutine via WaitGroup
			}
			activeMachineID.CompareAndSwap(conn.MachineID, 0)

			if pendingConn != nil {
				_ = conn.CloseSilent()
			} else {
				_ = conn.Close()
			}
			if ctx.Err() != nil {
				if pendingConn != nil {
					_ = pendingConn.Close()
					pendingConn = nil
				}
				return
			}
			if pendingConn == nil {
				slog.Info("disconnected, restarting reconnect cycle")
			}
		}
	}()

	sig := <-sigCh
	slog.Info("shutting down", "signal", sig)
	cancel()
	select {
	case <-loopDone:
	case <-time.After(3 * time.Second):
	}
}
