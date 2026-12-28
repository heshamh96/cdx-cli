#!/bin/sh
# Writes the .flatpakref files people open to install, with updates from <address>,
# and the .flatpakrepo file for people who add the address by hand or with Nix.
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
cat > "$2/cloud-drive-x.flatpakrepo" <<END
[Flatpak Repo]
Title=Cloud-Drive-X
Url=$1/repo
Homepage=https://cdx.meta-thinking.net
Comment=Google Drive and OneDrive in your file manager
GPGKey=$key
END
