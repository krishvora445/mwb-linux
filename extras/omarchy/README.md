# Omarchy (Hyprland + Quickshell) Setup Guide

Complete step-by-step guide to reproduce the full **Mouse Without Borders** setup on **Omarchy Linux** (Hyprland Wayland + Quickshell top bar) sharing mouse, keyboard, and clipboard with a Windows 11 laptop running **PowerToys Mouse Without Borders**.

## What This Gives You

- **Bidirectional mouse, keyboard & clipboard** (native Hyprland IPC edge detection + Wayland `wl-copy`/`wl-paste`, plus file copy over port `15100`).
- **Latest PowerToys `MWB\x01` (AES-256-GCM)** support (`crypto_mode = "gcm"`).
- **USB & Bluetooth LE (`uhid`) mouse/keyboard isolation** with clean hot-plug recovery (no dual cursor when a Bluetooth mouse sleeps/reconnects).
- **Smart reconnect behavior:** actively dials Windows for **3 minutes** on startup or disconnect, then stops dialing and switches to passive **listen-only** mode until the laptop comes back (or until you trigger reconnect via `SIGUSR1` / bar button).
- **Automatic startup on login:** runs via a `systemd --user` service bound to `graphical-session.target` (starts automatically with Hyprland with `HYPRLAND_INSTANCE_SIGNATURE` and `WAYLAND_DISPLAY` already set).
- **Emergency return hotkey:** `Ctrl+Alt+Right` forces control back to this Linux PC and releases held modifiers on Windows.
- **Omarchy top bar button (`MWB`)** right next to the network icon:
  - Shows live status (bright when connected, dimmed when connecting/listening/stopped).
  - **Left-click:** opens a popup card with connection status, active peer, cursor location, **Reconnect**, and **Stop**.
  - **Right-click:** immediately reconnects (starts the service if stopped, or sends `SIGUSR1` if running).
- **App launcher entry:** press `Super+Space` and search **MWB** (or **Mouse Without Borders**) to open the bar status/control popup.

---

## 1. Install Dependencies & Build

Omarchy ships `wl-clipboard` (`wl-copy`/`wl-paste`) by default. Install Go (via `mise`) and build + install `mwb` and the `mwb-ctl` helper:

```bash
# Install Go if not already installed
omarchy install dev-env go
eval "$(mise activate bash)"

# Clone, test, build, and install binaries to ~/.local/bin
git clone https://github.com/krishvora445/mwb-linux.git
cd mwb-linux
go test -race ./...
go build -o mwb ./cmd/mwb

install -D -m 755 mwb ~/.local/bin/mwb
install -D -m 755 extras/omarchy/mwb-ctl ~/.local/bin/mwb-ctl
```

---

## 2. Persistent `/dev/uinput`, Input Group & Wayland Flat Mouse Rule

This survives reboots and also stops libinput from adding pointer acceleration wobble to the virtual mouse on Wayland:

```bash
sudo modprobe uinput
echo 'uinput' | sudo tee /etc/modules-load.d/uinput.conf

# Named 70- so TAG+="uaccess" runs before systemd's 73-seat-late.rules
cat << 'EOF' | sudo tee /etc/udev/rules.d/70-mwb-uinput.rules
KERNEL=="uinput", GROUP="input", MODE="0660", TAG+="uaccess"
EOF

# Disable libinput acceleration on mwb's virtual absolute mouse
cat << 'EOF' | sudo tee /etc/udev/rules.d/99-mwb-libinput.rules
ACTION=="add|change", SUBSYSTEM=="input", ATTRS{name}=="mwb-mouse", ENV{LIBINPUT_ACCEL_PROFILE}="flat", ENV{LIBINPUT_ACCEL_SPEED}="0"
EOF

sudo udevadm control --reload-rules
sudo udevadm trigger --action=add /dev/uinput
sudo usermod -aG input "$USER"
```

> **Note:** Group membership (`input`) takes full effect on your next login/reboot. (If you want to test immediately without rebooting first, you can temporarily grant ACLs with `sudo setfacl -m u:$USER:rw /dev/uinput /dev/input/event*` — those disappear on reboot, where the persistent `input` group + udev rules take over.)

---

## 3. Allow MWB Ports Through UFW Firewall

Allow TCP ports `15100–15101` from your Windows laptop's subnet (example below is for an Omarchy Wi-Fi hotspot on `wlp0s20f0u8` using `10.42.0.0/24`; adjust the interface/subnet for your LAN if different):

```bash
# Find your Wi-Fi/LAN interface name if unsure: ip -br addr
sudo ufw allow in on wlp0s20f0u8 from 10.42.0.0/24 to any port 15100:15101 proto tcp comment "MWB from laptop hotspot"
sudo ufw status verbose
```

*(If both machines are on a home LAN like `192.168.1.0/24`, use `sudo ufw allow from 192.168.1.0/24 to any port 15100:15101 proto tcp comment "MWB LAN"` instead.)*

---

## 4. Configure `mwb` and PowerToys on Windows

### On Linux (`~/.config/mwb/config.toml`)

Get the 16-character **Security Key** from **PowerToys → Mouse Without Borders** on your Windows laptop (remove any spaces if displayed in groups), then create `~/.config/mwb/config.toml`:

```bash
mkdir -p -m 700 ~/.config/mwb
cat > ~/.config/mwb/config.toml << 'EOF'
# Mouse Without Borders Linux configuration
host = "10.42.0.227"          # Windows laptop IP
key = "YOUR_16_CHAR_KEY_HERE" # Security key from PowerToys MWB
name = "omarchy"              # Machine name shown in PowerToys (max 15 chars)
port = 15100                  # Base port (control = 15101, clipboard/files = 15100)
edge = "right"                # "right" if Linux is on the LEFT, Windows on the RIGHT
bidi = true                   # Enable bidirectional control
retry_timeout = "3m"          # Actively retry for 3m, then listen-only
clipboard = true
keyboard_layout = "auto"
crypto_mode = "gcm"           # "gcm" for latest PowerToys (MWB\x01), "cbc" for 0.101, "legacy" for <=0.100.2
EOF
chmod 600 ~/.config/mwb/config.toml
```

### On Windows (PowerToys → Mouse Without Borders)

1. Enable **Mouse Without Borders** (and **Start at sign-in** in PowerToys).
2. Under **Device layout**, drag the tiles to match your physical desk:
   - If Linux (`omarchy`) is on the **LEFT** and your laptop is on the **RIGHT**, set **`[omarchy] [YOUR-LAPTOP]`**.
   - *(If the tiles are reversed, your Linux mouse still works both ways, but your laptop's mouse/trackpad will only cross from the opposite edge!)*
3. Set **Easy mouse** = `Enabled`.
4. Set **Move mouse relatively** = `OFF`.
5. Set **Share clipboard** = `ON`.
6. Optional: if using a direct hotspot where Windows doesn't resolve `omarchy` via DNS, add `omarchy 10.42.0.1` under **IP address mapping** in PowerToys MWB.

---

## 5. Enable Desktop Autostart (`systemd --user`)

Install and enable the user service so `mwb` starts automatically every time Hyprland starts:

```bash
install -D -m 644 extras/omarchy/mwb.service ~/.config/systemd/user/mwb.service
systemctl --user daemon-reload
systemctl --user enable --now mwb.service

# Check status and logs
systemctl --user status mwb.service
journalctl --user -u mwb.service -f
```

`mwb.service` uses `WantedBy=graphical-session.target` and `After=graphical-session.target` so UWSM has already exported `HYPRLAND_INSTANCE_SIGNATURE` and `WAYLAND_DISPLAY` before `mwb` starts. It also defines `ExecReload=/bin/kill -USR1 $MAINPID` so `systemctl --user reload mwb.service` triggers an instant reconnect.

---

## 6. Add the `MWB` Button to the Omarchy Top Bar (Quickshell)

Omarchy's status bar runs in **Quickshell** (`omarchy-shell`) and loads user plugins from `~/.config/omarchy/plugins/<username>.<name>/`.

Install the plugin, validate it, and place it right next to the network icon (`omarchy.network`):

```bash
PLUGIN_ID="${USER}.mwb"
PLUGIN_DIR="$HOME/.config/omarchy/plugins/$PLUGIN_ID"
mkdir -p "$PLUGIN_DIR/i18n"

sed "s/krishlinuxpc\.mwb/${PLUGIN_ID}/g; s/\"krishlinuxpc\"/\"${USER}\"/g" \
  extras/omarchy/plugin/manifest.json > "$PLUGIN_DIR/manifest.json"
sed "s/krishlinuxpc\.mwb/${PLUGIN_ID}/g" \
  extras/omarchy/plugin/BarWidget.qml > "$PLUGIN_DIR/BarWidget.qml"
cp extras/omarchy/plugin/i18n/en.json "$PLUGIN_DIR/i18n/en.json"

# Validate and register the plugin, then place it beside the network icon
omarchy plugin validate "$PLUGIN_DIR"
omarchy-shell shell rescanPlugins
omarchy bar put "$PLUGIN_ID" --before omarchy.network
```

If you also changed the username from `krishlinuxpc`, update the IPC target in `~/.local/bin/mwb-ctl` (`krishlinuxpc.mwb` → `${USER}.mwb`):

```bash
sed -i "s/krishlinuxpc\.mwb/${USER}.mwb/g" ~/.local/bin/mwb-ctl
```

### Bar Button Controls

| Action | Behavior |
|--------|----------|
| **Left-click `MWB`** | Opens popup showing status (`Connected`, `Connecting…`, `Listening`, `Stopped`), peer name, cursor side, **Reconnect**, and **Stop** |
| **Right-click `MWB`** | Immediately reconnects (starts `mwb.service` if stopped, or sends `SIGUSR1` to restart the 3-minute active retry window) |
| **Hover `MWB`** | Tooltip with current connection status |

---

## 7. Make `MWB` Searchable in the App Launcher

Install the `.desktop` entry so typing **MWB** in the Omarchy app launcher (`Super+Space`) pops open the top-bar MWB status & control menu:

```bash
sed "s|\$HOME|$HOME|g" extras/omarchy/mwb.desktop > ~/.local/share/applications/mwb.desktop
update-desktop-database ~/.local/share/applications
```

---

## 8. Verify Everything Survives a Reboot

Reboot your PC and check:

```bash
id                                           # should include "input"
ls -la /dev/uinput                           # should be root:input 0660 (+ uaccess ACL)
systemctl --user is-active mwb.service       # should print "active"
~/.local/bin/mwb-ctl status                  # JSON showing "state": "connected"
omarchy-shell "${USER}.mwb" status           # should print "connected"
journalctl --user -u mwb.service -n 25       # handshake + classified input devices
```

### Troubleshooting Tips

- **Laptop mouse/trackpad doesn't cross from the expected side:** Check **Device layout** in PowerToys MWB on Windows (`[omarchy] [YOUR-LAPTOP]` when Linux is on the left).
- **Cursor stuck on laptop:** Press **`Ctrl+Alt+Right`** on your Linux keyboard to force control back immediately.
- **Connection fails immediately after upgrading PowerToys:** Make sure `crypto_mode = "gcm"` is set in `~/.config/mwb/config.toml` for PowerToys with `MWB\x01` `AuthenticatedStream`, and double-check that the 16-character security key has no typos or spaces.
- **Multiple screens / different laptop resolution:** Set `remote_width` and `remote_height` in `~/.config/mwb/config.toml` to match your Windows laptop's logical resolution so cursor edge return tracks accurately.
