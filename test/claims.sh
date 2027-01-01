#!/usr/bin/env bash
# What the website says about cdx migrate and cdx copy, tried with two stand-ins
# for OneDrive. Every line of that comparison must pass here.
# Usage: test/claims.sh path/to/cdx [case]   (Linux and macOS)
set -u
ALL="m-close c-close m-cut c-cut m-restart c-again m-pause c-pause m-space c-space c-local"
B=${CLAIMS:-/tmp/cdxclaims}
if [ $# = 1 ]; then
  pkill -f "onedrive.py $B/"; sleep .3; rm -rf "$B"; mkdir -p "$B"; bad=0; n=0
  for k in $ALL; do n=$((n + 2)); P=$((8900 + n)) bash "$0" "$1" $k > "$B/$k.log" 2>&1 & eval "p_${k/-/_}=$!"; done
  for k in $ALL; do eval "wait \$p_${k/-/_}" || bad=1; cat "$B/$k.log"; done; exit $bad
fi
K=$2 C=$(cd "$(dirname "$1")" && pwd)/$(basename "$1") F=$(cd "$(dirname "$0")" && pwd)/onedrive.py; H=$B/$K; Q=$((P + 1)); A=a$K Z=z$K; R=ok
rm -rf "$H"; mkdir -p "$H/A/Photos/2024" "$H/Z" "$H/c" "$H/cdx-a" "$H/cdx-z"; export HOME=$H CDX_HOME=$H/c CDX_DEV=1
no() { echo "  $K: FAIL $*"; R=bad; }
want() { local n=$1 m=$2 i; shift 2; for i in $(seq $((m * 5))); do eval "$*" >/dev/null 2>&1 && return 0; sleep .2; done; no "$n"; return 1; }
MB=40; head -c 40000000 /dev/urandom > "$H/A/Photos/big.bin"; for i in 1 2 3 4 5; do echo $i > "$H/A/Photos/2024/$i.txt"; done; echo top > "$H/A/top.txt"
from() { SLOW=.04 python3 "$F" "$H/A" $P >> "$H/a.log" 2>&1 & SA=$!; }; to() { python3 "$F" "$H/Z" $Q >> "$H/z.log" 2>&1 & SZ=$!; }
from; to; sleep 1; J=
for x in $A:$P $Z:$Q; do printf '[%s]\ntype = onedrive\ntenant_url = http://127.0.0.1:%s\ntenant_api_version = v1.0\ndrive_id = D\ndrive_type = personal\nclient_id = x\nclient_secret = y\ntoken = {"access_token":"t","token_type":"Bearer","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}\n\n' ${x%:*} ${x#*:} >> "$H/c/accounts.conf"
  J="$J,{\"name\":\"${x%:*}\",\"provider\":\"onedrive\",\"email\":\"${x%:*}@example.com\",\"mountpoint\":\"$H/cdx-${x:0:1}\",\"cacheLimit\":0,\"autostart\":false,\"kept\":[],\"full\":true}"; done
echo "{\"accounts\":[${J#,}]}" > "$H/c/state.json"; chmod 600 "$H/c/accounts.conf"
(cd "$H/A" && find . -type f -exec cksum {} + | sort) > "$H/before"
"$C" up >/dev/null 2>"$H/err" || no "up: $(cat "$H/err")"
sent() { awk '/^SENT .*big.bin/{n+=$NF} END{printf "%d", n/1e6}' "$H/a.log"; }
state() { "$C" --json migrate status | tr -d ' \n' | grep -o '"state":"[a-z]*"' | cut -d'"' -f4; }
id() { "$C" --json migrate status | tr -d ' \n' | grep -o '"id":"[^"]*"' | cut -d'"' -f4; }
same() { diff -r "$H/A" "$H/Z/In"; }
going() { want "a large file is on its way" 20 '[ "$(find "$H/Z.up" -type f -size +2000k 2>/dev/null | wc -l)" -ge 1 ]'; }
terminal() { python3 -c '
import os, pty, sys, time
pid, fd = pty.fork()
if pid == 0: os.execv(sys.argv[2], sys.argv[2:])
os.set_blocking(fd, False); end = time.time() + float(sys.argv[1])
while time.time() < end:
    try: sys.stdout.buffer.write(os.read(fd, 4096))
    except BlockingIOError: time.sleep(.05)
    except OSError: break
os.close(fd)' "$@"; } # a terminal window that is closed after some seconds
start() { "$C" migrate -r --background $A: $Z:In >/dev/null 2>"$H/err" || no "start: $(cat "$H/err")"; }
case $K in
m-close) terminal 4 "$C" migrate -r $A: $Z:In > "$H/out"; [ -e "$H/Z/In/Photos/big.bin" ] && no "it was over before the window closed"; want "goes on without the window" 40 '[ "$(state)" = done ]'; same || no differs;;
c-close) terminal 4 "$C" copy -r $A: $Z:In > "$H/out"; sleep 12; [ -e "$H/Z/In/Photos/big.bin" ] && no "copy went on"; pgrep -f "copy -r $A:" && no "still running";;
m-cut) start; going; "$C" migrate status > "$H/out"; grep -q '/s, about' "$H/out" || { sleep 2; "$C" migrate status > "$H/out"; }; grep -q '/s, about .* left' "$H/out" || no "no speed and time left: $(cat "$H/out")"
  kill $SA $SZ; want "waits" 30 '[ "$(state)" = waiting ]'; sleep ${LONG:-15}; [ "$(state)" = waiting ] || no "gave up: $(state)"; from; to; want "goes on by itself" 90 '[ "$(state)" = done ]'; same || no differs; [ "$(sent)" -le $((MB + 12)) ] || no "sent $(sent) MB of $MB";;
c-cut) "$C" copy -r $A: $Z:In > "$H/out" 2>&1 & X=$!; going; kill $SA $SZ; sleep 15; kill -0 $X 2>/dev/null || no "gave up at once: $(cat "$H/out")"; from; to; wait $X || no "failed: $(cat "$H/out")"; same || no differs;;
m-restart) start; going; pkill -9 -f "serve $A\$"; pkill -9 -f "serve $Z\$"; sleep 1; for m in a z; do umount -f "$H/cdx-$m" || fusermount3 -uz "$H/cdx-$m"; done >/dev/null 2>&1
  "$C" up >/dev/null || no "up again"; want "goes on after a restart" 60 '[ "$(state)" = done ]'; same || no differs; [ "$(sent)" -le $((MB + 12)) ] || no "sent $(sent) MB of $MB";;
c-again) "$C" copy -r $A: $Z:In > "$H/out" 2>&1 & X=$!; going; want "small ones are there" 10 '[ -e "$H/Z/In/top.txt" ]'; kill -9 $X; wait $X 2>/dev/null; one=$(sent); "$C" copy -r $A: $Z:In > "$H/out" 2>&1 || no "again: $(cat "$H/out")"; same || no differs
  [ "$(grep -c '^SENT top.txt' "$H/a.log")" = 1 ] || no "a finished file was sent again"; [ "$(sent)" -gt $MB ] || no "copy kept the half of a large file";;
m-pause) start; going; I=$(id); "$C" migrate pause $I >/dev/null; [ "$(state)" = paused ] || no paused; sleep 1; one=$(sent); sleep 4; [ "$(sent)" = "$one" ] || no "not still"; "$C" migrate continue $I >/dev/null; want continues 60 '[ "$(state)" = done ]'; same || no differs; [ "$(sent)" -le $((MB + 12)) ] || no "sent $(sent) MB of $MB"
  "$C" migrate cancel $I >/dev/null; "$C" migrate -r --background $A: $Z:Two >/dev/null; sleep 3; "$C" migrate cancel "$(id)" >/dev/null || no cancel; [ -z "$(state)" ] || no "still listed"; sleep 3; [ -e "$H/Z/Two/Photos/big.bin" ] && no "it went on";;
c-pause) "$C" copy -r $A: $Z:In > "$H/out" 2>&1 & X=$!; going; "$C" pause $A >/dev/null; wait $X && no "copy did not end"; grep -q 'copy again' "$H/out" || no "says: $(cat "$H/out")";;
m-space) echo 30000000 > "$H/Z.room"; start; want "says that space is missing" 20 '[ "$(state)" = paused ]'; "$C" migrate status | grep -q 'of space is needed' || no "says: $("$C" migrate status)"; grep -q '^PUT' "$H/z.log" && no "it had sent something already"; rm "$H/Z.room"; "$C" migrate continue "$(id)" >/dev/null; want "goes on with room" 60 '[ "$(state)" = done ]'; same || no differs;;
c-space) echo 30000000 > "$H/Z.room"; "$C" copy -r $A: $Z:In > "$H/out" 2>&1 && no "no error"; grep -q '^PUT' "$H/z.log" || no "it knew before";;
c-local) "$C" copy -r $A:Photos/2024 "$H" >/dev/null 2>&1 || no "to this computer"; diff -r "$H/A/Photos/2024" "$H/2024" || no differs; "$C" copy "$H/2024/1.txt" $Z:Up >/dev/null 2>&1 || no "from this computer"; cmp "$H/2024/1.txt" "$H/Z/Up/1.txt" || no differs; "$C" migrate -r "$H/2024" $Z:Up 2>&1 | grep -q 'between two drives' || no "migrate takes a folder of this computer";;
esac
# No move and no copy ever deletes or changes an original.
(cd "$H/A" && find . -type f -exec cksum {} + | sort) | diff "$H/before" - || no "THE ORIGINALS CHANGED"; grep -E '^(DELETE|PUT|PATCH)' "$H/a.log" && no "THE ORIGINAL DRIVE WAS TOLD TO CHANGE"
[ "$(find "$H/c" -name 'big.bin' -size +2000k | wc -l)" -eq 0 ] || no "stored on this device"
"$C" down >/dev/null 2>&1; kill $SA $SZ 2>/dev/null; [ $R = ok ] && echo "ok   $K"; [ $R = ok ]
