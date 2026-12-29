# cdx

Google Drive and OneDrive as ordinary folders on Linux and macOS, from one command line tool.

- See every online file without downloading it. Files download when you open them.
- **Free up space**: remove the local copy, keep the file online. This also works on files marked *always keep*, and removes the mark.
- **Keep on this device**: chosen files and folders are always local.
- **Edit in place**: save a file in the drive, and the change uploads by itself.

Prefer windows and buttons? [Cloud-Drive-X](https://github.com/heshamh96/Cloud-Drive-X) is the desktop app built on cdx.

> **First release.** Keep a backup of important files. Until Google has finished its review, it shows a warning page when you sign in, and only a limited number of people can.

## Install

- **Homebrew**, on Mac and Linux: `brew install meta-thinking/tap/cdx`
- **Flatpak:** `flatpak install https://meta-thinking.github.io/flatpak/cdx.flatpakref`, then run it as `flatpak run net.meta_thinking.cdx`
- Or a single program from [Releases](https://github.com/heshamh96/cdx-cli/releases/latest).

## Use

`google` in these examples is the name of an account, not of the service. A second Google account is called `google2`, or what you choose: `cdx login google --name work` makes it `work:Photos`. `cdx status` lists the names. [Step by step: several accounts, and moving a large folder on a server](https://cdx.meta-thinking.net/commands#accounts)

```sh
cdx login google            # or: cdx login onedrive
cdx up                      # the drives appear in your home folder
cdx status
cdx activity --watch        # what is uploading and downloading
cdx ls google:Photos        # which files are on this device?
cdx free google:Photos      # remove local copies, keep them online
cdx download google:Trip     # make available offline, once
cdx keep google:Work        # always keep on this device
cdx open google:notes.pdf    # open a file, downloading it if needed
cdx cancel google:big.mov   # end a download; the file stays online
cdx delete google:old.pdf   # delete here and online; asks first
cdx limit google 20G        # least recently used files are freed above this
cdx parallel 3              # how many files are downloaded at the same time
cdx speed --down 2M --up 500K   # the most syncing may use, a second; off = no limit
cdx copy google:report.pdf onedrive:Work      # between drives
cdx copy -r google:Photos onedrive:Backup     # a whole folder
cdx migrate -r google:Archive onedrive:       # very large folders, in the background
cdx autostart google on
cdx update                  # install the newest version; --check only looks
```

Drives are named after the account, so several accounts are easy to tell apart and never look like the official apps' folders:

```
~/cdx-you@gmail.com-Gdrive
~/cdx-you@outlook.com-onedrive
```

## On a server without a screen

cdx does everything the Cloud-Drive-X app does, so it needs no desktop:

- `cdx login google` prints a command and an address. Run the command (`ssh -N -L 53682:127.0.0.1:53682 you@server`) on the computer with the browser, leave it open, then open the address there and sign in. The last page says that you are signed in.
- Without that command the last page can't be reached. Its address holds your sign-in: paste it into the terminal, where it is not shown, and send it to nobody.
- `cdx autostart google on` starts the drive with the computer, also before anyone logs in.
- `cdx update` replaces cdx with the newest version. `cdx up` then moves the running drives to it.
- On Linux it needs `fuse3` (`sudo apt install fuse3`).

## OneDrive at work or school

cdx asks for access to everything you can open, so that folders others shared with you work too. If Microsoft says that an admin must approve this, `cdx login onedrive --limited` asks for your own files only. Some companies block every new app; [this page](https://cdx.meta-thinking.net/work) has a link their admin can use. Once more is allowed, `cdx login onedrive --again <account>` adds the shared folders.

## Paths

Every path can be `account:path` or a real path inside the drive folder. Add `--json` to any command for scripts.

## Moving very large folders

`cdx migrate -r <folder> <target folder>` brings a folder from one drive to another, however large it is and however small this device's disk:

- The files go straight through memory. Nothing is stored on this device, but everything passes through your internet connection.
- It runs in the background. Follow it with `cdx migrate status`, and use `pause`, `continue` and `cancel` with its number.
- Without a connection it waits. After a restart it continues, also in the middle of a file.
- Every file is checked with the checksum of the drive it arrives in.
- The originals stay. With `--delete-source`, each one goes to the trash of its drive after its copy was checked. Google Docs always stay, because the copy is an Office file.
- Google Drive takes at most 750 GB of uploads a day. A larger move waits and continues by itself.

## Pausing

`cdx pause` stops syncing until `cdx resume`. `cdx pause --for 2h` ends by itself. Add an account name for only that drive.

- Changes you make stay on this device and are sent after the pause, also after a restart.
- Moves and files to keep wait too, and continue where they were.
- Nothing downloads during a pause. Running downloads stop, and continue where they were afterwards. Files that are online only do not open until you resume.
- `cdx copy` does not use a paused drive.

`cdx pause google:Films/trip.mp4` pauses only that download, and `cdx resume google:Films/trip.mp4` goes on where it was. Other files take its place.

## Downloads

- A download that breaks off goes on by itself where it was, after the internet is back, after a restart and after a crash. Progress is saved every few seconds.
- Every finished file is compared with the checksum of the one online before it counts as being on this device. A damaged one is downloaded again.

## History and trash

- `cdx history` lists what was uploaded and downloaded in the last 3 days. `cdx history --days 7` keeps it for longer, up to 30 days.
- `cdx trash` lists deleted files, and `cdx trash restore google:report.pdf` brings one back.
- Google Drive shows its whole trash. A personal OneDrive shows what was deleted with cdx on this device. Microsoft lets no app restore files in work and school accounts, so cdx gives you the address of the recycle bin instead.
- On Linux, deleting and renaming still happens online at once.

## Right-click menu

Signing in adds cdx actions to your file manager: make available offline, free up space, keep on this device, copy sharing link, copy to another drive, and delete from this device and the cloud. Turn them off with `cdx menu off`.

- **GNOME Files**: in the right-click menu if `nautilus-python` is installed, otherwise under *Scripts*.
- **Dolphin, Nemo and Caja**: in the right-click menu.
- **Finder**: in the right-click menu when Cloud-Drive-X is installed, otherwise under *Quick Actions* or *Services*.

## Markers

A green circle with a check means a file, or everything in a folder, is on this device. A green ring with a check means a folder is partly on this device. A cloud means it is online only.

- **Finder**: when Cloud-Drive-X is installed. Drives then appear under *Locations*.
- **GNOME Files, Nemo and Caja**: with `nautilus-python`, `nemo-python` or `python-caja` installed. `cdx menu setup` installs it for GNOME Files, after your system asks for your password, and restarts Files.
- **Dolphin**: not yet. Use `cdx ls` or Cloud-Drive-X.

## Safety

- `copy` never replaces a different file unless you add `--overwrite`. Repeating an interrupted copy skips what is done.
- Google Docs, Sheets and Slides are copied as Word, Excel and PowerPoint files.
- `free` never removes a file that is open or not fully uploaded.

## How it works

cdx embeds [rclone](https://rclone.org) (MIT) for transfers, mounts and caching. Linux uses FUSE; macOS uses the built-in NFS client, so no kernel extension is needed. Each account runs in its own background process. Sign-in tokens are stored in `~/.config/cdx/accounts.conf`, readable only by you, and are sent only to Google or Microsoft.

## Build and test

```sh
go build -o cdx .
go test ./...
test/e2e.sh ./cdx           # real mounts, no account needed
```

## License

GPL-3.0. cdx is not affiliated with Google or Microsoft.
