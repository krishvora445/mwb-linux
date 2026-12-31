// internal/config/config.go
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/BurntSushi/toml"
)

const DefaultRetryTimeout = 3 * time.Minute

type Config struct {
	Host         string `toml:"host"`
	Key          string `toml:"key"`
	Name         string `toml:"name"`
	Port         int    `toml:"port"`
	RemoteWidth  int    `toml:"remote_width"`
	RemoteHeight int    `toml:"remote_height"`
	Edge         string `toml:"edge"`
	Bidi         *bool  `toml:"bidi"`          // nil = unset, treated as disabled
	RetryTimeout string `toml:"retry_timeout"` // active outbound retry duration (e.g. "3m"); empty = 3m
	Clipboard    *bool  `toml:"clipboard"`     // nil = unset, treated as enabled

	// FileTransfer controls the MWB file copy channel. nil = enabled.
	FileTransfer *bool `toml:"file_transfer"`

	// LegacyCrypto selects the stream encryption PowerToys used before 0.101: a
	// PBKDF2 salt and AES IV both fixed at build time, at 50,000 iterations.
	// Current PowerToys sends a random salt and IV in the clear ahead of the
	// ciphertext and derives at 100,000 iterations. nil = current scheme; set
	// this only when the Windows peer is pinned to an older PowerToys.
	LegacyCrypto *bool `toml:"legacy_crypto"`

	// CryptoMode selects the wire encryption scheme:
	//   "gcm"    - PowerToys MWB\x01 AuthenticatedStream (AES-256-GCM)
	//   "cbc"    - PowerToys 0.101 AES-256-CBC with per-connection salt+IV
	//   "legacy" - PowerToys <= 0.100.2 AES-256-CBC with fixed salt+IV
	// Empty defaults to "cbc" unless legacy_crypto = true.
	CryptoMode string `toml:"crypto_mode"`

	// FileDir is retained only so older configs continue to decode. Clipboard
	// files now use private cache staging and appear in a chosen folder on paste;
	// writing every copied file into a visible directory was incorrect MWB UX.
	// Deprecated: ignored.
	FileDir string `toml:"file_dir"`

	// MaxFileSize caps a single transfer in bytes. 0 = MWB's own 100 MB limit,
	// which a stock Windows peer neither exceeds nor accepts.
	MaxFileSize int64 `toml:"max_file_size"`

	// KeyboardLayout controls inbound Windows->Linux keyboard mapping. "auto"
	// detects the local Linux layout when possible; unsupported layouts fall back
	// to the US-compatible mapping.
	KeyboardLayout string `toml:"keyboard_layout"`

	// AccelMultiplier scales raw evdev deltas before they move the remote cursor
	// (outbound, Linux->Windows). The Windows side adds no acceleration of its
	// own, so this is the only outbound speed knob. <= 0 means unset.
	AccelMultiplier float64 `toml:"accel_multiplier"`

	// InboundMultiplier scales Windows->Linux cursor movement (the inbound,
	// absolute-mirror direction). 1.0 mirrors Windows 1:1; raise it for a faster
	// local cursor when Windows is in control. <= 0 means unset (defaults to 1).
	InboundMultiplier float64 `toml:"inbound_multiplier"`
}

func Load(path string) (*Config, error) {
	var cfg Config
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("config: host is required")
	}
	if cfg.Key == "" {
		return nil, fmt.Errorf("config: key is required")
	}
	if cfg.Port == 0 {
		cfg.Port = 15100
	}
	if cfg.Name == "" {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "linux"
		}
		cfg.Name = hostname
	}
	if len(cfg.Name) > 15 {
		cfg.Name = cfg.Name[:15]
	}
	if cfg.RemoteWidth == 0 {
		cfg.RemoteWidth = 1920
	}
	if cfg.RemoteHeight == 0 {
		cfg.RemoteHeight = 1080
	}
	if cfg.AccelMultiplier <= 0 {
		cfg.AccelMultiplier = 2.0
	}
	if cfg.InboundMultiplier <= 0 {
		cfg.InboundMultiplier = 1.0
	}
	if cfg.KeyboardLayout == "" {
		cfg.KeyboardLayout = "auto"
	}
	if cfg.Edge == "" {
		cfg.Edge = "left"
	}
	if cfg.RetryTimeout != "" {
		d, err := time.ParseDuration(cfg.RetryTimeout)
		if err != nil {
			return nil, fmt.Errorf("config: invalid retry_timeout %q: %w", cfg.RetryTimeout, err)
		}
		if d < 0 {
			return nil, fmt.Errorf("config: retry_timeout must be non-negative")
		}
	}
	switch cfg.CryptoMode {
	case "", "gcm", "cbc", "legacy":
	default:
		return nil, fmt.Errorf("config: invalid crypto_mode %q (expected gcm, cbc, or legacy)", cfg.CryptoMode)
	}

	// The config holds the plaintext security key — the only secret protecting
	// input injection. Tighten permissions to owner-only (0600) so other local
	// accounts can't read it. This self-heals older installs whose file was
	// created world-readable (0644) without requiring a manual chmod.
	if err := secureConfigPermissions(path); err != nil {
		slog.Warn("could not tighten config file permissions", "path", path, "err", err)
	}
	if len(cfg.Key) < 12 {
		slog.Warn("security key is short; use a long, random key — it is the only secret protecting keyboard/mouse injection",
			"length", len(cfg.Key))
	}

	return &cfg, nil
}

// secureConfigPermissions restricts the config file to 0600 (owner read/write)
// if it is currently group- or world-accessible.
func secureConfigPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil // already 0600 or tighter
	}
	return os.Chmod(path, 0o600)
}

func (c *Config) MessagePort() int {
	return c.Port + 1
}

// ClipboardPort is where file and clipboard channels are opened. MWB runs two
// listeners and they are not the same one:
//
//	skMessageServer   = new TcpServer(TcpPort + 1, TCPServerThread);
//	skClipboardServer = new TcpServer(TcpPort,     AcceptConnectionAndSendClipboardData);
//
// Control is TcpPort+1, which MessagePort returns. Clipboard is the base port,
// and ConnectToRemoteClipboardSocket dials it. Sending a file channel to the
// control port instead reaches TCPServerThread, which answers with a control
// Handshake and never routes the connection to the file receiver.
func (c *Config) ClipboardPort() int {
	return c.Port
}

// BidiEnabled reports whether bidirectional input sharing is enabled in config.
// An absent key defaults to false, preserving receive-only default behavior.
func (c *Config) BidiEnabled() bool {
	return c.Bidi != nil && *c.Bidi
}

// RetryDuration returns how long mwb actively retries outbound connections
// before switching to passive listen-only mode. Defaults to 3 minutes.
func (c *Config) RetryDuration() time.Duration {
	if c.RetryTimeout == "" {
		return DefaultRetryTimeout
	}
	d, err := time.ParseDuration(c.RetryTimeout)
	if err != nil || d < 0 {
		return DefaultRetryTimeout
	}
	return d
}

// ClipboardEnabled reports whether clipboard sharing should run. An absent
// clipboard key keeps it enabled, preserving the prior default behavior.
func (c *Config) ClipboardEnabled() bool {
	return c.Clipboard == nil || *c.Clipboard
}

// FileTransferEnabled reports whether the file copy channel should run.
// An absent setting is treated as enabled, matching clipboard.
func (c *Config) FileTransferEnabled() bool {
	return c.FileTransfer == nil || *c.FileTransfer
}

// LegacyCryptoEnabled reports whether to speak the pre-0.101 PowerToys stream
// encryption. An absent setting means the current scheme, which is what a
// stock, up-to-date Windows peer speaks.
func (c *Config) LegacyCryptoEnabled() bool {
	if c.CryptoMode == "legacy" {
		return true
	}
	if c.CryptoMode != "" {
		return false
	}
	return c.LegacyCrypto != nil && *c.LegacyCrypto
}

// AuthStreamEnabled reports whether to speak PowerToys' MWB\x01 AES-256-GCM
// AuthenticatedStream protocol.
func (c *Config) AuthStreamEnabled() bool {
	return c.CryptoMode == "gcm"
}

// FileDirectory resolves the legacy direct-download directory.
// Deprecated: clipboard file transfers no longer use this path.
func (c *Config) FileDirectory() string {
	if c.FileDir != "" {
		return os.ExpandEnv(c.FileDir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "mwb")
	}
	return filepath.Join(home, "Downloads", "mwb")
}
