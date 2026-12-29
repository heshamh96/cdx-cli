#!/usr/bin/env bash
# The installed app in a real GNOME desktop, used with a real mouse while files
# move and connections hang. A stand-in plays OneDrive.
#   desktop.sh clicks <new.flatpak>             every button, and the panel
#   desktop.sh update <old.flatpak> <new.flatpak>  a real update with the banner
# Pictures of every step end up in ./desktop. (Linux; needs GNOME Shell)
set -u; HERE=$(cd "$(dirname "$0")" && pwd); A=net.meta_thinking.CloudDriveX; T=$HOME/cdxdesk; P=8961; O=$PWD/desktop
if [ "${INSIDE:-}" = "" ]; then
  mkdir -p "$O" "$T/run"; chmod 700 "$T/run"; args=("$1"); shift; for f in "$@"; do args+=("$(realpath "$f")"); done
  exec env -i INSIDE=1 PATH="$PATH" LANG=C.UTF-8 USER="$USER" HOME="$HOME" XDG_RUNTIME_DIR="$T/run" XDG_CURRENT_DESKTOP=GNOME XDG_SESSION_TYPE=wayland LIBGL_ALWAYS_SOFTWARE="${SOFT:-1}" \
    XDG_DATA_DIRS="/usr/local/share:/usr/share:$HOME/.local/share/flatpak/exports/share" dbus-run-session -- bash "$0" "${args[@]}"
fi
BAD=0; no() { echo "FAIL $*"; BAD=1; }; ok() { echo "ok   $*"; }
X="flatpak run --command=cdx $A"

# The desktop
gsettings set org.gnome.shell enabled-extensions "['ubuntu-appindicators@ubuntu.com']"; gsettings set org.gnome.shell welcome-dialog-last-shown-version 99; gsettings set org.gnome.desktop.interface enable-animations false
gnome-shell --headless --unsafe-mode --virtual-monitor 1280x800 --wayland-display=w0 >"$O/shell.log" 2>&1 & SHELLPID=$!
for i in $(seq 60); do sleep .5; D=$(sed -n 's/.*public X11 display \(:[0-9]*\).*/\1/p' "$O/shell.log" | head -1); [ -n "$D" ] && break; done; [ -n "$D" ] || { tail -20 "$O/shell.log"; no "no desktop"; exit 1; }
export DISPLAY=$D WAYLAND_DISPLAY=w0 XAUTHORITY; XAUTHORITY=$(ls "$XDG_RUNTIME_DIR"/.mutter-Xwaylandauth* | head -1); dbus-update-activation-environment DISPLAY XAUTHORITY WAYLAND_DISPLAY; sleep 2
clear() { js "Main.overview.hide(); Main.messageTray.getSources().forEach(s=>s.destroy())" >/dev/null; } # GNOME starts with its overview open
js() { gdbus call --session -d org.gnome.Shell -o /org/gnome/Shell -m org.gnome.Shell.Eval "$1"; }
shot() { gdbus call --session -d org.gnome.Shell.Screenshot -o /org/gnome/Shell/Screenshot -m org.gnome.Shell.Screenshot.Screenshot false false "$O/$1.png" >/dev/null; }
wins() { js "global.get_window_actors().map(a=>{const w=a.meta_window,r=w.get_frame_rect();return [r.x,r.y,r.width,r.height].join(',')+' '+w.get_title()}).join('|')" | sed "s/^(true, '\"//;s/\"')$//" | tr '|' '\n'; }
# hold <x> <y> [seconds]: a click as a person makes it, not in the same instant
hold() { js "const C=imports.gi.Clutter; global.vd??=C.get_default_backend().get_default_seat().create_virtual_device(C.InputDeviceType.POINTER_DEVICE); global.vd.notify_absolute_motion(global.get_current_time()*1000,$1,$2)" >/dev/null; sleep .15
  js "global.vd.notify_button(global.get_current_time()*1000,1,1)" >/dev/null; sleep "${3:-.25}"; js "global.vd.notify_button(global.get_current_time()*1000,1,0)" >/dev/null; }
at() { read -r WX WY < <(wins | sed -n 's/^\([0-9]*\),\([0-9]*\),.* Cloud-Drive-X$/\1 \2/p' | head -1); hold $((WX + $1)) $((WY + $2)); } # in the app's window
want() { local s n=$1 m=$2; s=$(date +%s%N); shift 2; while ! eval "$*"; do [ $(( ($(date +%s%N) - s) / 1000000000 )) -ge "$m" ] && { no "$n: nothing happened"; shot "bad-${n// /-}"; return 1; }; sleep .2; done; ok "$n ($(( ($(date +%s%N) - s) / 1000000 )) ms)"; }
j() { timeout 12 $X --json "$@" 2>/dev/null; }
st() { j ls one: | python3 -c "import json,sys; [print(e['status'],e['kept'],e['wanted']) for e in json.load(sys.stdin) if e['path']=='$1']" 2>/dev/null; } # status kept wanted
drv() { j status | python3 -c "import json,sys; a=json.load(sys.stdin)[0]; print('running' if a['running'] else 'stopped', 'paused' if a.get('paused') or a.get('pausedUntil') or a.get('pause') else 'going')" 2>/dev/null; }; runs() { j status | grep -oE '"version": *"[^"]*"' | cut -d'"' -f4; }
act() { j activity | python3 -c "
import json,sys
for t in json.load(sys.stdin)[0]['transfers']: print(t['path'],'paused' if t.get('rested') else 'going')" 2>/dev/null; }
apps() { pgrep -fc '^(/app/bin/)?cloud-drive-x( --hidden)?$'; }; panels() { pgrep -fc 'cloud-drive-x --panel'; }
icon() { wins | sed -n 's/^\([0-9]*\),\([0-9]*\),\([0-9]*\),\([0-9]*\) null$/\1 \2 \3 \4/p' | head -1; }
# The panel can be "open" and still show nothing, so look at the picture itself.
panel() { read -r IX IY IW IH < <(icon); [ -n "${IX:-}" ] || { no "$1: no icon in the bar"; shot "bad-$1"; return; }; hold $((IX + IW / 2)) $((IY + IH / 2)); sleep 1.8; shot "$1"
  read -r PX PY PW PH < <(wins | sed -n 's/^\([0-9]*\),\([0-9]*\),\([0-9]*\),\([0-9]*\) Cloud-Drive-X activity$/\1 \2 \3 \4/p'); [ -n "${PX:-}" ] || { no "$1: no panel"; return; }
  python3 - "$O/$1.png" "$PX" "$PY" "$PW" "$PH" <<'Y' && ok "$1: the panel is drawn" || no "$1: the panel is not drawn"
import sys; from PIL import Image
x,y,w,h=map(int,sys.argv[2:]); i=Image.open(sys.argv[1]).convert('RGB').crop((x,y,x+w,y+h)); n=sum(c for c,p in i.getcolors(1<<24) if min(p)>=240); t=sum(c for c,p in i.crop((20,8,w-60,h-8)).getcolors(1<<24) if max(p)<140); print('     background', 100*n//(w*h), '%, writing', t, 'points'); sys.exit(n<w*h*.5 or t<400)
Y
}

# The cloud and the account
mkdir -p "$T"/cloud/{Films,Many,Work} "$HOME/cdx-m" "$HOME/.config/cdx"; for i in one two three; do head -c 20000000 /dev/urandom > "$T/cloud/Films/$i.mp4"; done; for i in $(seq 40); do head -c 300000 /dev/urandom > "$T/cloud/Many/f $i.bin"; done; echo report > "$T/cloud/Work/report.txt"
SLOW=$([ "$1" = update ] && echo .15 || echo .05) LAG=.2 UPSLOW=.05 python3 "$HERE/onedrive.py" "$T/cloud" $P >"$O/cloud.log" 2>&1 & CLOUD=$!
printf '[one]\ntype = onedrive\ntenant_url = http://127.0.0.1:%s\ntenant_api_version = v1.0\ndrive_id = D\ndrive_type = personal\nclient_id = x\nclient_secret = y\ntoken = {"access_token":"t","token_type":"Bearer","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}\n' $P > "$HOME/.config/cdx/accounts.conf"; chmod 600 "$HOME/.config/cdx/accounts.conf"
echo '{"parallel":2,"accounts":[{"name":"one","provider":"onedrive","email":"me@example.com","mountpoint":"'"$HOME"'/cdx-m","cacheLimit":0,"autostart":false,"kept":[],"full":true}]}' > "$HOME/.config/cdx/state.json"
# offer <bundle>: puts it into the place where the installed app looks for updates
offer() { [ -d "$T/repo" ] || ostree init --mode=archive-z2 --repo="$T/repo"; flatpak build-import-bundle "$T/repo" "$1" >/dev/null 2>&1; flatpak build-update-repo "$T/repo" >/dev/null; }
# newest <version>: what GitHub would say once that version is published
newest() { openssl req -x509 -newkey rsa:2048 -nodes -days 2 -keyout "$T/k.pem" -out "$T/c.pem" -subj /CN=github.com -addext subjectAltName=DNS:github.com 2>/dev/null
  python3 - "$1" "$T" 8963 >"$O/newest.log" 2>&1 <<'Y' &
import socket, ssl, sys, threading
v, t, p = sys.argv[1], sys.argv[2], int(sys.argv[3]); c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain(t + '/c.pem', t + '/k.pem')
s = socket.create_server(('127.0.0.1', p))
def one(k):
    try:
        print(k.recv(4096).split(b'\r\n')[0], flush=True); k.sendall(b'HTTP/1.1 200 OK\r\n\r\n'); k = c.wrap_socket(k, server_side=True); q = k.recv(4096).split()[1].decode(); print(q, flush=True)
        k.sendall(f"HTTP/1.1 302 Found\r\nLocation: https://github.com{q.replace('latest', 'tag/v' + v)}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".encode()); k.close()
    except OSError as e: print(e, flush=True)
while True: threading.Thread(target=one, args=(s.accept()[0],)).start()
Y
  NEWEST=$!; ENV=(--env=HTTPS_PROXY=http://127.0.0.1:8963 --env=SSL_CERT_FILE="$T/c.pem" --filesystem="$T"); }
offer "$2"; flatpak remote-add --user --if-not-exists --no-gpg-verify t "file://$T/repo"; flatpak install --user -y --noninteractive t $A 2>&1 | tail -1
$X --version; $X up one || no up; ENV=(); NEWEST=
if [ "$1" = update ]; then # the app looks for a new version 15 seconds after its start
  head -c 25000000 /dev/urandom > "$T/up.bin"; $X download one:Work >/dev/null; $X keep one:Many >/dev/null; want "Many arrives" 60 '[ "$(st Many | cut -d" " -f1)" = local ]'
  WAS=$($X --version | cut -d' ' -f3); NOW=$(basename "$3" | grep -oE '[0-9]+\.[0-9]+\.[0-9]+'); offer "$3"; newest "$NOW"
fi
setsid nohup flatpak run "${ENV[@]}" $A >"$O/app1.log" 2>&1 </dev/null & sleep 9; clear; sleep 1; shot 01-start; wins
hold 60 700; sleep 1 # the mouse only exists after its first use
[ "$(apps)" = 1 ] || no "$(apps) apps"; panel_ready() { [ -n "$(icon)" ]; }; want "icon in the bar" 40 panel_ready

case $1 in
clicks)
  echo "-- a kept folder hangs"; touch "$T/cloud.stall"
  at 811 287; want "always keep Films" 6 '[ "$(st Films | cut -d" " -f2)" = True ]'; sleep 5; shot 02-hangs
  at 781 332; want "download Many" 6 '[ "$(st Many | cut -d" " -f3)" = True ]'; sleep .7
  at 811 377; want "always keep Work" 5 '[ "$(st Work | cut -d" " -f2)" = True ]'; sleep .7
  at 811 377; want "stop keeping Work" 5 '[ "$(st Work | cut -d" " -f2)" = False ]'; sleep .7
  at 841 332; want "cancel Many" 8 '[ "$(st Many | cut -d" " -f3)" = False ]'; sleep .7
  at 823 81; sleep .8; at 590 414; want "pause" 6 '[[ "$(drv)" = "running paused"* ]]'; sleep 1; shot 03-paused
  at 903 178; want "resume" 6 '[[ "$(drv)" = "running going"* ]]'; sleep 1
  at 914 81; want "stop" 12 '[[ "$(drv)" = stopped* ]]'; sleep 1; shot 04-stopped
  at 914 81; want "start" 12 '[[ "$(drv)" = running* ]]'; sleep 4
  echo "-- Activity"; at 383 169; sleep 2; shot 05-activity; at 908 259; want "pause a file" 5 'act | grep -q paused'; F=$(act | grep paused | cut -d' ' -f1); echo "     $F"; sleep 1.2; shot 06-file-paused
  at 908 259; want "resume the same file" 5 'act | grep -q "$F going" && ! act | grep -q paused'; sleep 1.2
  at 939 259; want "cancel a file" 8 '! act | grep -q "$F"'; sleep 1; shot 07-cancelled
  echo "-- the panel"; panel 08-panel; if [ -n "${PX:-}" ]; then
    hold $((PX + 298)) $((PY + 102)); want "pause a file in the panel" 5 'act | grep -q paused'; sleep 1; shot 09-panel-paused
    hold $((PX + 298)) $((PY + 102)); want "resume it in the panel" 5 '! act | grep -q paused'; sleep 1; at 80 480; sleep 1; fi
  panel 10-panel-again; at 80 480; sleep 1; [ -z "$(wins | grep activity)" ] && ok "a click elsewhere closes the panel" || no "the panel stays"
  echo "-- Trash"; echo x > "$T/cloud/Work/gone.txt"; $X sync one >/dev/null; $X delete one:Work/gone.txt --yes >/dev/null; $X ls one:Work | grep -q gone && no "delete"
  at 465 169; sleep 2.5; shot 11-trash; at 896 295; want "restore" 8 '[ -e "$T/cloud/Work/gone.txt" ] && $X ls one:Work | grep -q gone'
  echo "-- free up space, and everything arrives in the end"; at 303 169; sleep 1.5; at 841 287; want "free up Films" 12 '[ "$(st Films)" = "online False False" ]'; sleep 1.5; shot 12-freed
  rm "$T/cloud.stall"; at 781 287; want "Films arrives" 60 '[ "$(st Films | cut -d" " -f1)" = local ]'; for i in one two three; do cmp "$T/cloud/Films/$i.mp4" "$HOME/cdx-m/Films/$i.mp4" || no "$i differs"; done
  echo "-- the whole cloud says nothing"; touch "$T/cloud.mute"; sleep 65 # what it said before is old by now
  at 823 81; sleep .8; at 590 414; want "pause in the silence" 6 '[[ "$(drv)" = "running paused"* ]]'; sleep 1; shot 16-mute-paused
  at 903 178; want "resume in the silence" 6 '[[ "$(drv)" = "running going"* ]]'; sleep 1
  at 811 377; want "keep in the silence" 6 '[ "$(st Work | cut -d" " -f2)" = True ]'; sleep .7
  at 914 81; want "stop in the silence" 20 '[[ "$(drv)" = stopped* ]]'; sleep 1; at 914 81; want "start in the silence" 20 '[[ "$(drv)" = running* ]]'; sleep 2; shot 17-mute-started; rm "$T/cloud.mute"; sleep 4
  echo "-- changed with cdx, seen by the window"; $X pause one >/dev/null; sleep 6; shot 13-outside-paused; $X resume one >/dev/null; $X down one; sleep 6; shot 14-outside-stopped; $X up one; sleep 7; shot 15-outside-started
  echo "-- opened again while the app hangs"; p=$(pgrep -f '^(/app/bin/)?cloud-drive-x$' | head -1); echo "     app $p" ;;
update)
  banner() { shot 02-banner; python3 - "$O/02-banner.png" <<'Y'
import sys; from PIL import Image # the window's top line turns blue
i=Image.open(sys.argv[1]).convert('RGB').crop((960,100,1110,140)); sys.exit(sum(c for c,p in i.getcolors(1<<24) if p[2]>200 and p[0]<100)<600)
Y
  }; want "the banner offers $NOW" 40 banner
  OLD=$(pgrep -f '^(/app/bin/)?cloud-drive-x' | tr '\n' ' '); $X download one:Films >/dev/null; [ "${UPLOAD:-1}" = 1 ] && cp "$T/up.bin" "$HOME/cdx-m/Work/up.bin"; sleep 7; act
  N=$(wins | sed -n 's/^\([0-9]*\),\([0-9]*\),.* Cloud-Drive-X$/\1/p'); [ -n "$N" ] || no "no window"; at 888 63; echo "     pressed Update"
  for i in $(seq 15); do sleep 4; echo "     $(date +%T) apps $(apps) panels $(panels) drive $(drv) $(runs) icon $(icon | tr ' ' ,)"; [ "$i" = 4 ] && shot 03-during; done; shot 04-after
  V=$($X --version | cut -d' ' -f3); [ "$V" = "$NOW" ] && ok "installed $V, was $WAS" || no "still $V"
  want "the drive moved to $V" 90 '[ "$(drv) $(runs)" = "running going $V" ]'
  for p in $OLD; do [ -e /proc/$p ] && no "an old process stayed: $(tr '\0' ' ' < /proc/$p/cmdline)"; done; [ "$(apps)" = 1 ] && ok "one app" || no "$(apps) apps"; [ "$(panels)" = 1 ] && ok "one panel" || no "$(panels) panels"
  want "icon in the bar" 60 panel_ready; panel 05-panel; at 80 480; sleep .5
  sleep 2; shot 07-folders; want "Films is still here" 90 '[ "$(st Films | cut -d" " -f1)" = local ]'; for i in one two three; do cmp "$T/cloud/Films/$i.mp4" "$HOME/cdx-m/Films/$i.mp4" || no "$i differs"; done
  [ "${UPLOAD:-1}" = 1 ] && want "the upload arrives" 90 'cmp -s "$T/up.bin" "$T/cloud/Work/up.bin"'
  [ "$(st Many | cut -d' ' -f1-2)" = "local True" ] && ok "kept files are still here" || no "Many is $(st Many)"
  echo "     downloaded $(awk '/^SENT/{n+=$4} END{printf "%.1f", n/1e6}' "$O/cloud.log") MB of 72.0 MB"
  at 823 81; sleep .8; at 590 414; want "pause works afterwards" 6 '[[ "$(drv)" = "running paused"* ]]'; shot 06-paused ;;
esac
$X down one >/dev/null; flatpak kill $A 2>/dev/null; kill $CLOUD $SHELLPID $NEWEST; grep -hiE 'panic|deadlock|checksum' "$HOME"/.config/cdx/run/one.log && BAD=1; cp "$HOME"/.config/cdx/run/one.log "$O/drive.log"
[ $BAD = 0 ] && echo "ok $1"; exit $BAD
