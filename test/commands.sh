#!/usr/bin/env bash
# Uses every command and every option of cdx once, and looks at what really
# happened. It fails when cdx has a command or an option that is not tried here.
# Two stand-ins for OneDrive play the clouds.
# Usage: test/commands.sh path/to/cdx   (Linux and macOS)
#        NATIVE=1 test/commands.sh /Applications/Cloud-Drive-X.app/Contents/MacOS/cdx
# The second uses the drives in Finder, and needs a Mac with no accounts in cdx.
set -u
C=$(cd "$(dirname "$1")" && pwd)/$(basename "$1") F=$(cd "$(dirname "$0")" && pwd)/onedrive.py; H=${COMMANDS:-/tmp/cdxcommands}; P=${P:-8880}; Q=$((P + 1)); bad=0
pkill -f "onedrive.py $H/"; "$C" version >/dev/null 2>&1; rm -rf "$H"; mkdir -p "$H/A/Work/Sub" "$H/B" "$H/c" "$H/bin" "$H/cdx-a" "$H/cdx-b"
export PATH="$H/bin:$PATH"; S=$H/c; if [ -n "${NATIVE:-}" ]; then
  S=$HOME/.config/cdx; grep -q '"name"' "$S/state.json" 2>/dev/null && { echo "sign out of all accounts first"; exit 1; }; mkdir -p "$S"; rmdir "$H/cdx-a" "$H/cdx-b"
else export CDX_DEV=1 HOME=$H CDX_HOME=$S; fi
ok() { echo "ok    $1"; }; no() { echo "FAIL  $*"; bad=1; }
x() { echo "$*" >> "$H/used"; "$C" "$@" 2>&1; }      # every use is written down
is() { local n=$1 m=$2 i; shift 2; for i in $(seq $((m * 5))); do eval "$*" >/dev/null 2>&1 && { ok "$n"; return 0; }; sleep .2; done; no "$n"; return 1; }
says() { local n=$1 want=$2 out; shift 2; out=$(x "$@"); if grep -qiE -- "$want" <<< "$out"; then ok "$n"; else no "$n, says: $out"; fi; }
st() { "$C" ls "$1" | awk -v f="${1#*:}" '$NF==f{print $1}'; }
for x in open xdg-open; do printf '#!/bin/sh\necho "$1" >> %s\n' "$H/opened" > "$H/bin/$x"; chmod +x "$H/bin/$x"; done
for f in one two three; do head -c 9000000 /dev/urandom > "$H/A/$f.bin"; done; for f in four; do head -c 3000000 /dev/urandom > "$H/A/$f.bin"; done; echo note > "$H/A/note.txt"; echo in > "$H/A/Work/in.txt"; echo deep > "$H/A/Work/Sub/deep.txt"; echo old > "$H/A/old.txt"; echo old2 > "$H/A/old2.txt"
SLOW=.15 python3 "$F" "$H/A" $P > "$H/a.log" 2>&1 & SA=$!; python3 "$F" "$H/B" $Q > "$H/b.log" 2>&1 & SB=$!; sleep 1
says "no accounts yet" "no accounts yet" status; J=
for a in a:$P b:$Q; do printf '[%s]\ntype = onedrive\ntenant_url = http://127.0.0.1:%s\ntenant_api_version = v1.0\ndrive_id = D\ndrive_type = personal\nclient_id = x\nclient_secret = y\ntoken = {"access_token":"t","token_type":"Bearer","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}\n\n' ${a%:*} ${a#*:} >> "$S/accounts.conf"
  J="$J,{\"name\":\"${a%:*}\",\"provider\":\"onedrive\",\"email\":\"${a%:*}@example.com\",\"mountpoint\":\"$H/cdx-${a%:*}\",\"cacheLimit\":0,\"autostart\":false,\"kept\":[],\"full\":true}"; done
echo "{\"accounts\":[${J#,}]}" > "$S/state.json"; chmod 600 "$S/accounts.conf"; M=$H/cdx-a

echo "-- drives";       says "open a stopped drive" "not running.*cdx up a" open a
says "up" "a is running" up; is "both drives are there" 10 '[ -e "$M/note.txt" ] && { [ -L "$H/cdx-b" ] || mount | grep -q cdx-b; }'
says "up --running" "a is running" up --running; says "status" "b@example.com +running" status; says "status of one" "a@example.com" status a; says "--json" '"running": *true' --json status
says "status of a wrong name" "no account called" status nobody
[ -n "${NATIVE:-}" ] && is "the drives are in Finder" 2 'readlink "$M" | grep -q Library/CloudStorage'
echo "-- files";        says "ls" "online .*note.txt" ls a:; says "ls of a folder" "in.txt" ls a:Work; says "ls of what is not there" "no|not" ls a:nothing
says "open a drive" "opened" open a; is "it is the folder" 2 'grep -qx "$M" "$H/opened"'; says "open a file" "opened" open a:note.txt; is "it is the file" 2 'grep -qx "$M/note.txt" "$H/opened"'
says "download" "." download a:note.txt; is "is on this device" 20 '[ "$(st a:note.txt)" = local ]'
says "free" "freed" free a:note.txt; is "is online only, and still online" 5 '[ "$(st a:note.txt)" = online ] && [ -s "$H/A/note.txt" ]'
says "keep" "stay" keep a:Work; is "the folder arrives" 30 '[ "$(st a:Work/Sub/deep.txt)" = local ]'; is "is marked as kept" 2 '"$C" --json ls a: | tr -d " \n" | grep -q "\"path\":\"Work\"[^}]*\"kept\":true"'
says "unkeep" "." unkeep a:Work; is "is not marked anymore" 2 '"$C" --json ls a: | tr -d " \n" | grep -q "\"path\":\"Work\"[^}]*\"kept\":false"'; is "and stays on this device" 2 '[ "$(st a:Work/in.txt)" = local ]'
says "link" "https://1drv.example/view/anonymous/" link a:note.txt
says "delete asks first" "." delete a:old.txt < /dev/null; is "nothing deleted without a yes" 1 '[ -e "$H/A/old.txt" ]'
says "delete --yes" "." delete --yes a:old.txt; is "gone online and here" 10 '[ ! -e "$H/A/old.txt" ] && ! stat "$M/old.txt"'; says "delete -y" "." delete -y a:old2.txt
says "trash" "old.txt" trash; says "trash of one" "old2.txt" trash a; says "trash restore" "is back" trash restore a:old.txt; is "it is back online and here" 15 '[ "$(cat "$H/A/old.txt")" = old ] && [ "$(cat "$M/old.txt")" = old ]'
echo late > "$H/A/late.txt"; says "sync" "." sync a; is "finds a new file" 20 '[ -e "$M/late.txt" ]' || "$C" ls a:
ls "$M/Work/Sub" >/dev/null; echo d > "$H/A/Work/Sub/new.txt"; "$C" sync a >/dev/null; is "finds a new file deep inside" 20 'ls "$M/Work/Sub" | grep -q new.txt'
rm "$H/A/Work/Sub/new.txt"; "$C" sync a >/dev/null; is "a file deleted online goes away" 20 '! ls "$M/Work/Sub" | grep -q new.txt'
echo "-- traffic";      says "parallel" "same time: 3" parallel; says "parallel 1" "same time: 1" parallel 1; says "parallel 99" "from 1 to" parallel 99
going() { for f in one two three; do st a:$f.bin; done | grep -c downloading; }
for f in one two three; do echo "download a:$f.bin" >> "$H/used"; "$C" download a:$f.bin >/dev/null 2>&1 & done; sleep 1   # it waits for the file
says "activity" "one.bin|two.bin|three.bin" activity; n=$("$C" --json activity a | python3 -c 'import json,sys; print(sum(1 for t in json.load(sys.stdin)[0]["transfers"] if t["direction"] == "down" and t["done"] > 0))'); [ "$n" = 1 ] && ok "one at a time" || no "one at a time, but $n"
(echo "activity --watch" >> "$H/used"; exec "$C" activity --watch > "$H/watch" 2>&1) & W=$!; sleep 1; kill $W; [ -s "$H/watch" ] && ok "activity --watch" || no "activity --watch"
now=$(for f in one two three; do [ "$(st a:$f.bin)" = downloading ] && echo $f; done | head -1); says "cancel" "." cancel a:$now.bin; is "stays online" 5 '[ "$(st a:$now.bin)" = online ] || [ "$(st a:$now.bin)" = partial ]'; sleep 2; case $(st a:$now.bin) in online|partial) ok "and does not come back";; *) no "came back";; esac
x parallel 3 >/dev/null; is "the others arrive" 30 '[ "$(for f in one two three; do st a:$f.bin; done | grep -c local)" = 2 ]'
kill $SA; SLOW=.001 python3 "$F" "$H/A" $P >> "$H/a.log" 2>&1 & SA=$!; sleep 1
says "speed" "no limit" speed; says "speed --down" "Downloads: 500 KiB" speed --down 500K; says "speed too low" "at least 50K" speed --down 1K; sleep 1; b=$(date +%s); x download a:four.bin >/dev/null; is "arrives" 30 '[ "$(st a:four.bin)" = local ]'; t=$(($(date +%s) - b)); [ $t -ge 4 ] && [ $t -le 15 ] && ok "3 MB at 500K took $t s" || no "3 MB at 500K took $t s"
says "speed --up" "Uploads: 500 KiB" speed --down off --up 500K; sleep 1; b=$(date +%s); head -c 3000000 /dev/urandom > "$H/up.bin"; cp "$H/up.bin" "$M/up.bin"; is "goes up whole" 40 'cmp "$H/up.bin" "$H/A/up.bin"'; t=$(($(date +%s) - b)); [ $t -ge 4 ] && ok "3 MB up at 500K took $t s" || no "3 MB up at 500K took $t s"; says "speed off" "Uploads: no limit" speed --up off
says "history" "downloaded|four.bin" history; is "history of one" 10 'x history a | grep -q up.bin'; says "history --days" "." history --days 7; is "days are kept" 1 '"$C" --json history | tr -d " " | grep -q "\"days\":7"'; says "history --days 99" "from 1 to" history --days 99
says "limit" "." limit a 20G; is "limit is kept" 1 '"$C" --json status a | tr -d " " | grep -q "\"cacheLimit\":21474836480"'; says "limit off" "." limit a off
says "pause" "a is paused" pause a; echo waits > "$M/waits.txt"; sleep 3; [ -e "$H/A/waits.txt" ] && no "sent while paused" || ok "nothing is sent"; says "resume" "syncing" resume a; is "sent after it" 20 '[ -e "$H/A/waits.txt" ]'
says "pause --for" "." pause --for 3s b; is "ends by itself" 10 '"$C" --json status b | tr -d " " | grep -q "\"paused\":false"'
echo "-- between drives"; says "copy" "copied 1" copy a:note.txt b:C; says "copy -r" "copied 2" copy -r a:Work b:C; diff -r "$H/A/Work" "$H/B/C/Work" && ok same || no differs
echo other > "$H/B/C/note.txt"; says "copy keeps a different file" "left alone" copy a:note.txt b:C; says "copy --overwrite" "copied 1" copy --overwrite a:note.txt b:C; is "is replaced" 2 'cmp "$H/A/note.txt" "$H/B/C/note.txt"'
says "migrate -r" "finished. 2 of 2" migrate --recursive a:Work b:M; echo other > "$H/B/M/note.txt"; says "migrate keeps a different file" "different file" migrate a:note.txt b:M; says "migrate --overwrite" "finished" migrate --overwrite a:note.txt b:M
says "migrate --background" "in the background" migrate --background -r a: b:All; I=$("$C" --json migrate status | tr -d ' \n' | grep -o '"id":"[^"]*"' | tail -1 | cut -d'"' -f4); says "migrate pause" "paused" migrate pause "$I"; says "migrate status" "Paused" migrate status; says "migrate continue" "goes on" migrate continue "$I"
is "the whole drive is over" 40 'diff -r "$H/A" "$H/B/All"'; says "migrate cancel" "off the list" migrate cancel "$I"
echo "-- the rest";     says "menu" "are on|are off" menu status; says "menu on" "." menu on; says "menu status" "are on" menu status; says "menu off" "$([ -n "${NATIVE:-}" ] && echo "be turned off" || echo "are off")" menu off
says "autostart needs on or off" "use on or off" autostart a maybe                       # really used by test/server.sh
says "login of a wrong kind" "." login dropbox; says "login --again, another service" "not a google account" login google --again a
for o in "" --limited; do echo "login onedrive $o --no-browser --client-id x --client-secret y --name n --folder n" >> "$H/used"; "$C" login onedrive $o --no-browser --client-id x --client-secret y --name n --folder "$H/n" > "$H/login$o" 2>&1 < /dev/null & L=$!; for i in $(seq 40); do grep -q 'state=' "$H/login$o" && break; sleep .2; done; kill $L 2>/dev/null; wait $L 2>/dev/null; done
grep -q 'state=' "$H/login" && grep -q 'state=' "$H/login--limited" && ok "login shows the address to sign in" || no "login: $(cat "$H/login")"; ! cmp -s "$H/login" "$H/login--limited" && ok "login --limited asks for something else" || no "--limited is the same"
says "update --check" "up to date|is ready" update --check
ls "$H/cdx-b/C" >/dev/null; says "down one" "b is stopped" down b; if [ -n "${NATIVE:-}" ]; then is "its files stay in sight" 5 '[ -e "$H/cdx-b/C/note.txt" ]'; else is "its folder is empty" 5 '[ -z "$(ls "$H/cdx-b")" ]'; fi; says "logout" "signed out" logout b; is "forgets the sign-in" 1 '! grep -q "^\[b\]" "$S/accounts.conf"'; [ -s "$H/B/C/note.txt" ] && ok "files stay online" || no "LOST ONLINE FILES"
says "down" "a is stopped" down; is "nothing runs" 5 '! pgrep -f "$C serve"'
[ -n "${NATIVE:-}" ] && "$C" logout a >/dev/null 2>&1
n=$(for i in 1 2 3; do mkdir -p "$H/r$i"; CDX_DEV=1 CDX_HOME=$H/names "$C" login local --root "$H/r$i" --folder "$H/n$i"; done | grep -o 'up local.*' | tr '\n' ' '); [ "$n" = "up local up local2 up local3 " ] && ok "more accounts get a number" || no "names: $n"
echo "-- is every command and option here?"
python3 - "$C" "$H/used" <<'PY' || bad=1
import re, subprocess, sys
cdx, used = sys.argv[1], [l.split() for l in open(sys.argv[2])]
elsewhere = {'serve': 'it is what up starts', 'update': 'installs: test/update.sh', 'completion': '', 'help': ''}
def walk(cmd):
    t = subprocess.run([cdx, *cmd, '--help'], capture_output=True, text=True).stdout; miss = []
    mine = [u for u in used if [w for w in u if w != '--json'][:len(cmd)] == cmd]
    m = re.search(r'Available Commands:\n(.*?)\n\n', t, re.S); subs = [l.split()[0] for l in m[1].splitlines()] if m else []
    if cmd and not mine: miss.append(' '.join(cmd))
    if cmd:
        for short, long in re.findall(r'^\s+(?:-(\w), )?--([\w-]+)', t.split('Global Flags')[0], re.M):
            if long != 'help' and not any('--' + long in u or (short and '-' + short in u) for u in mine): miss.append(' '.join(cmd) + ' --' + long)
    for s in subs:
        if s not in elsewhere: miss += walk(cmd + [s])
    return miss
miss = walk([])
print('FAIL  not tried: ' + ', '.join(miss) if miss else 'ok    every command and option was tried'); sys.exit(bool(miss))
PY
kill $SA $SB 2>/dev/null; echo "$(grep -c . "$H/used") uses"; exit $bad
