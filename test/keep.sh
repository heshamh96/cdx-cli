#!/usr/bin/env bash
# Counts every byte that a stand-in for OneDrive sends while downloads are
# stopped, killed, cut off, paused or damaged. Nothing may be paid for twice.
# Usage: test/keep.sh path/to/cdx [case]   (Linux)
set -u
if [ $# = 1 ]; then
  bad=0; for k in stop kill cut pause bad always frozen; do bash "$0" "$1" $k > "/tmp/cdxkeep-$k.log" 2>&1 & eval "p_$k=$!"; done
  for k in stop kill cut pause bad always frozen; do eval "wait \$p_$k" || bad=1; cat "/tmp/cdxkeep-$k.log"; done; exit $bad
fi
K=$2 C=$(cd "$(dirname "$1")" && pwd)/$(basename "$1") F=$(cd "$(dirname "$0")" && pwd)/onedrive.py; case $K in stop) P=8951;; kill) P=8952;; cut) P=8953;; bad) P=8954;; always) P=8955;; pause) P=8956;; frozen) P=8957;; esac
H=/tmp/cdxkeep-$K; pkill -f "onedrive.py $H/" ; fusermount3 -uz $H/cdx-m 2>/dev/null; rm -rf $H; mkdir -p $H/cloud $H/c $H/cdx-m; export HOME=$H CDX_HOME=$H/c CDX_DEV=1 SLOW=.05
head -c 60000000 /dev/urandom > $H/cloud/big.bin; serve() { python3 $F $H/cloud $P >> $H/srv.log 2>&1 & S=$!; sleep .7; }; serve; R=ok; no() { echo "  $K: FAIL $*"; R=bad; }
printf '[one]\ntype = onedrive\ntenant_url = http://127.0.0.1:%s\ntenant_api_version = v1.0\ndrive_id = D\ndrive_type = personal\nclient_id = x\nclient_secret = y\ntoken = {"access_token":"t","token_type":"Bearer","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}\n' $P > $H/c/accounts.conf; chmod 600 $H/c/accounts.conf
echo '{"accounts":[{"name":"one","provider":"onedrive","email":"me@example.com","mountpoint":"'$H'/cdx-m","cacheLimit":0,"autostart":false,"kept":[],"full":true}]}' > $H/c/state.json
up() { timeout 30 $C up one >/dev/null || no up; }; up; M=$H/cdx-m; [ $K = bad ] && echo once > $H/cloud.bad; [ $K = always ] && touch $H/cloud.bad
have() { $C --json activity | python3 -c 'import json,sys; a=json.load(sys.stdin)[0]; print(max([t.get("done",0) for t in a["transfers"]]+[0])//1000000)'; }
$C download one:big.bin >/dev/null; sleep 6; echo "  $K: $(have) MB before"
case $K in
stop) $C down one >/dev/null; up;;
kill) W=$(pgrep -f "serve one" | while read p; do tr "\0" "\n" < /proc/$p/environ 2>/dev/null | grep -qx "HOME=$H" && echo $p; done); kill -9 $W || no "not killed"; sleep .5; fusermount3 -uz $M; up;;
cut) kill $S; sleep 6; serve;;
frozen) hold() { W=$(pgrep -f "serve one" | while read p; do tr "\0" "\n" < /proc/$p/environ 2>/dev/null | grep -qx "HOME=$H" && echo $p; done); kill -STOP $W || no "not frozen"; }
  hold; timeout 60 $C up --running >/dev/null || no "did not recover"; hold; timeout 60 $C down one >/dev/null || no "did not stop"; up;;
pause) for i in 1 2 3; do $C pause one:big.bin >/dev/null || no pause; sleep 1; $C resume one:big.bin >/dev/null || no resume; sleep 1; done;;
esac
sleep 1.5; echo "  $K: $(have) MB after"
T=$(date +%s); for i in $(seq 60); do [ "$($C ls one: | grep -c '^local')" = 1 ] && break; sleep .7; done; echo "  $K: complete after $(( $(date +%s) - T )) s more"
sleep .3; kill $S; cmp $H/cloud/big.bin $M/big.bin || [ $K = always ] || no "file differs"
echo "  $K: sent $(awk '/^SENT/{n+=$4} END{printf "%.1f", n/1e6}' $H/srv.log) MB for a file of 60.0 MB, $R"; grep -i 'checksum\|panic\|damaged' $H/c/run/one.log | cut -c1-200
N=$(awk '/^SENT/{n+=$4} END{printf "%d", n/1e6}' $H/srv.log); W=61; [ $K = kill ] && W=82; [ $K = frozen ] && W=103; # each forced end costs at most the last 21 MB
[ $K = bad ] || [ $K = always ] && W=121
[ "$N" -le $W ] || no "sent $N MB, at most $W"
[ $R = bad ] && tail -5 $H/c/run/one.log | cut -c1-250; $C down one >/dev/null; [ $R = ok ]
