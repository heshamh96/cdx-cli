#!/bin/sh
# Puts a finished "Release build" on the update address, after which installed
# Flatpaks offer the new version. Usage: publish.sh <run number> <version>
set -eu
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
gh run download "$1" -R heshamh96/cdx-cli -n site -D "$work/new"
git clone -q --depth 1 https://github.com/meta-thinking/flatpak.git "$work/repo"
cd "$work/repo"
rm -rf repo ./*.flatpakref ./*.flatpakrepo
tar xf "$work/new/site.tar" -C .
git add -A
git -c user.name="$(git config user.name || echo heshamh96)" -c user.email="${GIT_EMAIL:-24191100+heshamh96@users.noreply.github.com}" commit -qm "Cloud-Drive-X and cdx $2"
git push -q origin main
echo "published $2"
