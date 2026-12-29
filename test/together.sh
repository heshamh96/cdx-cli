#!/usr/bin/env bash
# Uses everything at once while the connection to the cloud hangs, then updates
# in the middle of it. Whatever is pressed must answer at once, and every file
# must still arrive whole. Freeing a file that was read just now takes the 5
# seconds that rclone keeps it open. Usage: test/together.sh older/cdx newer/cdx   (Linux)
set -u; abs() { echo "$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"; }
O=$(abs "$1") C=$(abs "$2") F=$(cd "$(dirname "$0")" && pwd)/onedrive.py P=8957 H=/tmp/cdxtogether BAD=0; no() { echo "FAIL $*"; BAD=1; }
pkill -f "onedrive.py $H/"; fusermount3 -uz $H/cdx-m 2>/dev/null; rm -rf $H; mkdir -p $H/cloud/{Kept,Once,Other} $H/c $H/cdx-m; export HOME=$H CDX_HOME=$H/c CDX_DEV=1 SLOW=.02 LAG=.05
for i in 1 2 3 4; do head -c 8000000 /dev/urandom > $H/cloud/Kept/k$i.bin; head -c 8000000 /dev/urandom > $H/cloud/Once/o$i.bin; done; echo small > $H/cloud/Other/small.txt
python3 $F $H/cloud $P >> $H/srv.log 2>&1 & S=$!; sleep 1
printf '[one]\ntype = onedrive\ntenant_url = http://127.0.0.1:%s\ntenant_api_version = v1.0\ndrive_id = D\ndrive_type = personal\nclient_id = x\nclient_secret = y\ntoken = {"access_token":"t","token_type":"Bearer","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}\n' $P > $H/c/accounts.conf; chmod 600 $H/c/accounts.conf
echo '{"parallel":3,"accounts":[{"name":"one","provider":"onedrive","email":"me@example.com","mountpoint":"'$H'/cdx-m","cacheLimit":0,"autostart":false,"kept":[],"full":true}]}' > $H/c/state.json
# q <most ms> <cdx> <arguments>: must work, and in time
q() { local most=$1 c=$2 s r ms o=$H/out$BASHPID; shift 2; s=$(date +%s%N); timeout 60 $c "$@" >$o 2>&1; r=$?; ms=$(( ($(date +%s%N) - s) / 1000000 )); echo "$ms ms: $*"; [ $r = 0 ] || no "$* ended with $r: $(head -c 200 $o)"; [ $ms -le $most ] || no "$* took $ms ms"; }
all() { for x in "ls one:Kept" "status" "activity" "pause one:Kept/k1.bin" "resume one:Kept/k1.bin" "free one:Other" "trash one" "pause one" "resume one" "download one:Other" "cancel one:Once/o1.bin" "download one:Once/o1.bin" "free one:Once/o2.bin" "download one:Once/o2.bin"; do q ${MOST:-$(case $x in free*) echo 8000;; *) echo 2500;; esac)} $1 $x; done; }
v() { $C --json status | grep -oE '"version":"[^"]*"' | cut -d'"' -f4; }
q 15000 $O up one; [ $BAD = 0 ] || exit 1; [ "$(cat $H/cdx-m/Other/small.txt)" = small ] || no "small file"
touch $H/cloud.stall; q 2500 $O keep one:Kept; q 2500 $O download one:Once; sleep 4
echo "== the connection hangs"; all $O
echo "== stopped and started in the middle, so everything continues by itself"; q 8000 $O down one; q 15000 $O up one; sleep 3; all $O
echo "== all of it at the same time"; (MOST=9000; for i in 1 2 3; do (all $O) & done; wait) > $H/par 2>&1; grep -vE '^[0-9]+ ms' $H/par | grep -v 'not being downloaded' && BAD=1; tail -2 $H/par
echo "== updated in the middle"; q 20000 $C up --running; [ "$(v)" = "$($C --version | cut -d' ' -f3)" ] || no "still runs $(v)"; sleep 2; all $C
echo "== an update that was cut short"; q 8000 $C down one; q 5000 $C up --running; $C --json status | grep -q '"running":false' || no "a drive that the user stopped came back"
touch $H/c/run/one.moving; q 15000 $C up --running; $C --json status | grep -q '"running":true' || no "the drive stayed stopped"
rm $H/cloud.stall; for i in $(seq 90); do [ "$($C ls one:Kept 2>&1 | grep -c ^local)$($C ls one:Once 2>&1 | grep -c ^local)" = 44 ] && break; sleep .5; done
for f in Kept/k{1..4} Once/o{1..4}; do cmp $H/cloud/$f.bin $H/cdx-m/$f.bin || no "$f differs"; done; $C ls one:Kept; $C ls one:Once
q 20000 $C down one; kill $S; grep -iE 'panic|deadlock|DATA RACE' $H/c/run/one.log && BAD=1; [ $BAD = 0 ] && echo "ok together"; exit $BAD
