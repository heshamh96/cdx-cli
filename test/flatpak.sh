#!/usr/bin/env bash
# Installs a built .flatpak and checks that its drive works from the host.
# Usage: test/flatpak.sh bundle.flatpak app-id
set -eu
flatpak install --user -y --noninteractive "$1"
cdx() { flatpak run --env=CDX_DEV=1 --command=cdx "$2" "${@:3}"; }
run() { cdx "" "$APP" "$@"; }
APP=$2; CLOUD="$HOME/flatpak-cloud"; MNT="$HOME/cdx-me@example.com-local"
mkdir -p "$CLOUD"; echo hello > "$CLOUD/f"
trap 'cat ~/.config/cdx/run/local.log || true' ERR
run login local --root "$CLOUD"
run up
mount | grep -F "$MNT"                       # visible outside the sandbox
[ "$(cat "$MNT/f")" = hello ]
echo new > "$MNT/n"; sleep 8; [ "$(cat "$CLOUD/n")" = new ]
run free local: ; run ls local: | grep online
"$HOME/.local/share/nautilus/scripts/cdx/Always keep on this device" "$MNT/f"
sleep 3; run ls local:f | grep kept
run autostart local on; grep "flatpak" ~/.config/systemd/user/cdx-local.service
run down; ! mount | grep -F "$MNT"
systemctl --user start cdx-local; sleep 6; [ "$(cat "$MNT/f")" = hello ]
run logout local; ! mount | grep -F "$MNT"
[ -f "$CLOUD/f" ]
echo "flatpak ok"
