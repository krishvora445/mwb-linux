# Omarchy Integration for mwb-linux

Files for running `mwb` automatically with Omarchy (Hyprland + Quickshell bar) and controlling it from the top bar and app launcher.

## Quick Reinstall

```bash
# 1. Build and install mwb + control script
go build -o mwb ./cmd/mwb
install -D -m 755 mwb ~/.local/bin/mwb
install -D -m 755 extras/omarchy/mwb-ctl ~/.local/bin/mwb-ctl

# 2. Persistent uinput / input permissions + Wayland flat libinput rule
sudo modprobe uinput
echo 'uinput' | sudo tee /etc/modules-load.d/uinput.conf
echo 'KERNEL=="uinput", GROUP="input", MODE="0660", TAG+="uaccess"' | sudo tee /etc/udev/rules.d/70-mwb-uinput.rules
echo 'ACTION=="add|change", SUBSYSTEM=="input", ATTRS{name}=="mwb-mouse", ENV{LIBINPUT_ACCEL_PROFILE}="flat", ENV{LIBINPUT_ACCEL_SPEED}="0"' | sudo tee /etc/udev/rules.d/99-mwb-libinput.rules
sudo udevadm control --reload-rules && sudo udevadm trigger --action=add /dev/uinput
sudo usermod -aG input "$USER"

# 3. Allow MWB ports from laptop subnet through UFW (adjust interface/subnet as needed)
sudo ufw allow in on wlp0s20f0u8 from 10.42.0.0/24 to any port 15100:15101 proto tcp comment "MWB from laptop hotspot"

# 4. Systemd user service (autostarts with Hyprland graphical-session.target)
install -D -m 644 extras/omarchy/mwb.service ~/.config/systemd/user/mwb.service
systemctl --user daemon-reload
systemctl --user enable --now mwb.service

# 5. Omarchy Quickshell top bar widget + app launcher entry
PLUGIN_ID="${USER}.mwb"
mkdir -p ~/.config/omarchy/plugins/"$PLUGIN_ID"/i18n
sed "s/krishlinuxpc\.mwb/${PLUGIN_ID}/g; s/\"krishlinuxpc\"/\"${USER}\"/g" extras/omarchy/plugin/manifest.json > ~/.config/omarchy/plugins/"$PLUGIN_ID"/manifest.json
sed "s/krishlinuxpc\.mwb/${PLUGIN_ID}/g" extras/omarchy/plugin/BarWidget.qml > ~/.config/omarchy/plugins/"$PLUGIN_ID"/BarWidget.qml
cp extras/omarchy/plugin/i18n/en.json ~/.config/omarchy/plugins/"$PLUGIN_ID"/i18n/en.json
omarchy-shell shell rescanPlugins
omarchy bar put "$PLUGIN_ID" --before omarchy.network

sed "s|\$HOME|$HOME|g" extras/omarchy/mwb.desktop > ~/.local/share/applications/mwb.desktop
update-desktop-database ~/.local/share/applications
```

Create `~/.config/mwb/config.toml` (chmod `0600`) with your Windows peer IP, security key, `name`, `edge = "right"`, `bidi = true`, `retry_timeout = "3m"`, and `crypto_mode = "gcm"` (for PowerToys MWB\x01).
