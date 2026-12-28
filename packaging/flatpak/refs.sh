#!/bin/sh
# Writes the .flatpakref files people open to install, with updates from <address>.
# Usage: refs.sh <address> <folder>
set -eu
key=$(base64 < "$(dirname "$0")/updates.gpg" | tr -d '\n')
write() { cat > "$3/$2.flatpakref" <<END
[Flatpak Ref]
Name=$1
Branch=master
Title=$2
IsRuntime=false
Url=$4/repo
SuggestRemoteName=cloud-drive-x
GPGKey=$key
RuntimeRepo=https://flathub.org/repo/flathub.flatpakrepo
END
}
write net.meta_thinking.cdx cdx "$2" "$1"
write net.meta_thinking.CloudDriveX Cloud-Drive-X "$2" "$1"
