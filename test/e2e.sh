#!/usr/bin/env bash
# End-to-end tests with real mounts. A local folder plays the cloud, so no
# account is needed. Each scenario has its own home and runs in parallel.
# Usage: test/e2e.sh path/to/cdx
set -u
CDX=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
HERE=$(cd "$(dirname "$0")" && pwd)
export CDX CDX_DEV=1 HERE
BASE=$(mktemp -d "${TMPDIR:-/tmp}/cdxe.XXXX"); BASE=$(cd "$BASE" && pwd -P)

fail() { echo "FAIL: $*"; exit 1; }
wait_for() { local i; for i in $(seq 1 "$1"); do eval "$2" && return 0; sleep 0.5; done; fail "timed out: $2"; }
mounted() { mount | grep -qF " $1 "; }
start() {
  "$CDX" login local --name d --root "$CLOUD" >/dev/null || fail login
  "$CDX" up d >/dev/null || fail up
  mounted "$MNT" || fail "not really mounted"
}
status_of() { "$CDX" ls "d:$1" | awk '{print $1}'; }

t_free() {
  head -c 3000000 /dev/urandom > "$CLOUD/a.bin"; start
  [ "$(status_of a.bin)" = online ] || fail "should start online-only"
  cmp "$MNT/a.bin" "$CLOUD/a.bin" || fail "wrong content"
  wait_for 20 '[ "$(status_of a.bin)" = local ]'
  "$CDX" free "$MNT/a.bin" || fail "free"
  [ "$(status_of a.bin)" = online ] || fail "still local"
  [ -z "$(find "$CDX_HOME/cache/vfs" -type f -size +0)" ] || fail "bytes left on disk"
  [ -s "$CLOUD/a.bin" ] || fail "ONLINE COPY LOST"
  cmp "$MNT/a.bin" "$CLOUD/a.bin" || fail "did not come back"
}
t_open_file() {
  head -c 3000000 /dev/urandom > "$CLOUD/a.bin"; start
  exec 5<"$MNT/a.bin"; head -c 10 <&5 >/dev/null
  if [ "$(uname)" = Linux ]; then
    "$CDX" free d:a.bin | grep -q "left alone" || fail "freed an open file"
  else "$CDX" free d:a.bin >/dev/null; fi # NFS has no open files; reads just refetch
  cat <&5 | wc -c | grep -q 2999990 || fail "open file broke"
  exec 5<&-
}
t_look() { # Looking at a folder downloads nothing; opening and copying do.
  [ "$(uname)" = Linux ] || return 0
  mkdir "$CLOUD/pics"; for i in 1 2 3; do head -c 700000 /dev/urandom > "$CLOUD/pics/$i"; done
  echo small > "$CLOUD/pics/note"; cp "$CLOUD/pics/1" "$CLOUD/pics/thumbnail.png"; head -c 20000000 /dev/urandom > "$CLOUD/pics/big"; start
  as() { local n=$1; shift; (exec -a "$n" "$@"); }
  for i in 1 2 3 note; do
    as /usr/bin/nautilus head -c 4096 "$MNT/pics/$i" | cmp - <(head -c 4096 "$CLOUD/pics/$i") || fail "wrong start of $i"
    as gdk-pixbuf-thumbnailer cat "$MNT/pics/$i" >/dev/null 2>&1 && fail "a preview could read $i"
    # Desktops also give this job to programs that play videos.
    as ffmpeg cat "$MNT/pics/$i" "$HOME/.cache/thumbnails/x.png" 2>/dev/null | cmp -s - "$CLOUD/pics/$i" && fail "a player drew a preview of $i"
    as file cat "$MNT/pics/$i" | cmp - "$CLOUD/pics/$i" || fail "file read something else in $i"
  done
  sleep 2; [ "$(status_of pics | sort -u)" = online ] || fail "looking downloaded: $("$CDX" ls d:pics)"
  [ -z "$(find "$CDX_HOME/cache/vfs" -type f -size +0)" ] || fail "looking left bytes on disk"
  # A file manager that reads all of a small file may draw a preview itself. A
  # big one it copies, and then the file is complete here.
  as nautilus cat "$MNT/pics/1" | cmp - "$CLOUD/pics/1" || fail "a small copy is different"
  sleep 1; [ "$(status_of pics/1)" = online ] || fail "a preview downloaded the file"
  as nautilus cat "$MNT/pics/big" | cmp - "$CLOUD/pics/big" || fail "a big copy is different"
  wait_for 20 '[ "$(status_of pics/big)" = local ]'
  cmp "$MNT/pics/1" "$CLOUD/pics/1" || fail "opened differently"; wait_for 20 '[ "$(status_of pics/1)" = local ]'
  as gdk-pixbuf-thumbnailer cat "$MNT/pics/1" | cmp - "$CLOUD/pics/1" || fail "no preview of a file that is here"
  cat "$MNT/pics/thumbnail.png" >/dev/null || fail "open a file called thumbnail"
  cat "$MNT/pics/note" >/dev/null; wait_for 20 '[ "$(status_of pics/note)" = local ]'
  [ "$(status_of pics/2)" = online ] || fail "a neighbour was downloaded"
  # Several files and folders marked at once all come.
  mkdir -p "$CLOUD/many/in"; echo a > "$CLOUD/many/a"; echo b > "$CLOUD/many/in/b"; "$CDX" sync d >/dev/null
  wait_for 20 '"$CDX" ls d: | grep -q many'
  "$CDX" menu run download "$MNT/pics/2" "$MNT/pics/3" "$MNT/many" >/dev/null || fail "mark several"
  wait_for 40 '[ "$(status_of many/in/b)$(status_of pics/2)$(status_of pics/3)" = locallocallocal ]'
}
t_write() {
  start; echo hello > "$MNT/n.txt" || fail write; mkdir "$MNT/dir"; echo x > "$MNT/dir/x"
  "$CDX" free d: >/dev/null || fail free
  [ "$(cat "$MNT/n.txt")" = hello ] || fail "LOST A NEW FILE"
  wait_for 40 '[ "$(cat "$CLOUD/n.txt" 2>/dev/null)" = hello ]'
  mv "$MNT/n.txt" "$MNT/m.txt"; wait_for 20 '[ -f "$CLOUD/m.txt" ] && [ ! -f "$CLOUD/n.txt" ]'
  rm -r "$MNT/dir"; wait_for 20 '[ ! -d "$CLOUD/dir" ]'
  # Every way programs save a file reaches the cloud: in place, by putting a new
  # file over it, and with a backup of the old one.
  echo more >> "$MNT/m.txt"; wait_for 20 '[ "$(cat "$CLOUD/m.txt")" = "hello
more" ]'
  echo swap > "$MNT/.m.new"; mv "$MNT/.m.new" "$MNT/m.txt"; wait_for 20 '[ "$(cat "$CLOUD/m.txt")" = swap ]'
  echo backup > "$MNT/.m.new"; mv "$MNT/m.txt" "$MNT/m.bak"; mv "$MNT/.m.new" "$MNT/m.txt"; rm "$MNT/m.bak"
  wait_for 20 '[ "$(cat "$CLOUD/m.txt")" = backup ]'; wait_for 20 '[ "$(ls -A "$CLOUD")" = m.txt ]'
}
t_keep() {
  mkdir -p "$CLOUD/long"; for i in 1 2 3 4 5 6; do head -c 3000000 /dev/urandom > "$CLOUD/long/$i"; done
  mkdir "$CLOUD/k"; echo one > "$CLOUD/k/1"; echo two > "$CLOUD/k/2"; echo no > "$CLOUD/no"; start
  "$CDX" keep d:k >/dev/null || fail keep
  wait_for 20 '[ "$(status_of k | sort -u)" = local ]'
  [ "$(status_of no)" = online ] || fail "downloaded too much"
  "$CDX" free d:k/1 | grep -q "Freed" || fail "could not free a kept file"
  [ "$(status_of k/1)" = online ] || fail "kept file not freed"
  "$CDX" ls d:k | grep -v "k/1$" | grep -vq kept && fail "the rest of the folder lost its mark"
  "$CDX" ls d:k/1 | grep -q kept && fail "a freed file is still marked"
  "$CDX" free d:k >/dev/null || fail "free kept folder"
  [ "$(status_of k | sort -u)" = online ] || fail "kept folder not freed"
  # One file can be freed while a kept folder still downloads.
  "$CDX" keep d:long >/dev/null; "$CDX" free d:long/6 >/dev/null || fail "free while downloading"
  wait_for 40 '[ "$(status_of long/5)" = local ]'; [ "$(status_of long/6)" = online ] || fail "a freed file came back"
  # Asked for once: it comes, and is not kept.
  mkdir -p "$CLOUD/once/in"; echo 1 > "$CLOUD/once/1"; echo 2 > "$CLOUD/once/in/2"
  "$CDX" sync d >/dev/null;   wait_for 20 '"$CDX" ls d: | grep -q once'
  "$CDX" download d:once | grep -q "is being downloaded" || fail download
  wait_for 40 '[ "$(status_of once/in/2)" = local ]'; wait_for 20 '! grep -q "\"fetch\"" "$CDX_HOME/state.json"'
  "$CDX" --json ls d:once/1 | grep -q '"kept":false,"wanted":false' || fail "a file asked for once is kept: $("$CDX" --json ls d:once/1)"
  wait_for 20 '"$CDX" ls d: | grep once | grep -q ^local'
  # Freeing a folder frees what is deep in it.
  "$CDX" free d:once | grep -q "from 2 files" || fail "free a folder"
  [ "$(status_of once/in/2)" = online ] || fail "still here"
}
t_rename() {
  mkdir -p "$CLOUD/k/sub"; echo one > "$CLOUD/a"; echo two > "$CLOUD/k/sub/2"; start
  "$CDX" keep d:a >/dev/null && "$CDX" keep d:k/sub >/dev/null || fail keep
  wait_for 20 '[ "$(status_of a)" = local ]'
  mv "$MNT/a" "$MNT/b"; "$CDX" ls d:b | grep -q kept || fail "rename lost the keep mark"
  echo more >> "$MNT/b"; mv "$MNT/b" "$MNT/c"; "$CDX" ls d:c | grep -q kept || fail "edit and rename lost the keep mark"
  mv "$MNT/k" "$MNT/z"; "$CDX" ls d:z/sub | grep -q kept || fail "folder rename lost the keep mark"
  wait_for 120 'grep -q more "$CLOUD/c" 2>/dev/null'
}
t_limit() {
  for i in 1 2 3; do head -c 2000000 /dev/urandom > "$CLOUD/$i"; done; start
  "$CDX" keep d:1 >/dev/null; wait_for 20 '[ "$(status_of 1)" = local ]'
  cat "$MNT/2" "$MNT/3" >/dev/null; sleep 6
  "$CDX" limit d 3M >/dev/null || fail limit
  wait_for 20 '[ "$(status_of 2)" = online ] && [ "$(status_of 3)" = online ]'
  [ "$(status_of 1)" = local ] || fail "removed a kept file"
}
t_restart() {
  echo v1 > "$CLOUD/f"; start; cat "$MNT/f" >/dev/null; echo pending > "$MNT/p"
  "$CDX" down d >/dev/null || fail down
  mounted "$MNT" && fail "still mounted"
  [ "$(cat "$CLOUD/p")" = pending ] || fail "LOST A PENDING UPLOAD"
  "$CDX" up d >/dev/null || fail "second up"
  [ "$(cat "$MNT/f")" = v1 ] || fail content
  "$CDX" logout d >/dev/null || fail logout
  [ -f "$CLOUD/f" ] || fail "logout deleted online files"
}
t_versions() { # the app and the command line installed together, one of them older
  local old="$BASE/cdx-0.1.0" new="$BASE/cdx-0.2.0"
  [ -x "$new" ] || { echo "note  no go: versions not checked"; return; }
  runs() { "$new" --json status d | grep -o '"version": *"[^"]*"'; }
  CDX=$old; echo v1 > "$CLOUD/f"; start; runs | grep -q 0.1.0 || fail "should run the old one"
  sed -i.bak 's/"name": "d"/"name": "d", "newer": 1/' "$CDX_HOME/state.json"
  "$old" limit d 5G >/dev/null || fail limit; grep -q '"newer": 1' "$CDX_HOME/state.json" || fail "the old one dropped a newer setting"
  "$new" ls d: | grep -q f || fail "new cdx, old drive"
  "$new" up d >/dev/null || fail "new up"; runs | grep -q 0.2.0 || fail "should move to the new one"
  [ "$(cat "$MNT/f")" = v1 ] || fail content
  "$old" up d >/dev/null; runs | grep -q 0.2.0 || fail "the old one must not take over"
  "$old" free d:f >/dev/null || fail "old cdx, new drive"
  "$new" down d >/dev/null; "$new" up --running >/dev/null; "$new" status d | grep -q stopped || fail "must not start a stopped drive"
}
t_delete() {
  mkdir -p "$CLOUD/dir/sub" "$CLOUD/m"; echo a > "$CLOUD/dir/sub/a"; echo b > "$CLOUD/b"; echo c > "$CLOUD/c"; start
  cat "$MNT/dir/sub/a" "$MNT/b" >/dev/null; "$CDX" keep d:dir >/dev/null
  "$CDX" delete d:b </dev/null 2>&1 | grep -q -- "--yes" || fail "should ask first"
  "$CDX" --json delete d:b | grep -q error || fail "json should need --yes"; [ -f "$CLOUD/b" ] || fail "DELETED WITHOUT ASKING"
  "$CDX" delete --yes d:b d:nothing >/dev/null 2>&1 && fail "a missing file should be an error"
  [ -f "$CLOUD/b" ] || fail "should check all paths first"
  "$CDX" delete --yes d:b >/dev/null || fail file
  [ ! -e "$CLOUD/b" ] || fail "file still online"; wait_for 12 '[ ! -e "$MNT/b" ]'
  "$CDX" delete -y "$MNT/dir" | grep -q Deleted || fail folder
  [ ! -e "$CLOUD/dir" ] || fail "folder still online"; wait_for 12 '[ ! -e "$MNT/dir" ]'
  grep -q '"dir"' "$CDX_HOME/state.json" && fail "kept mark stayed"
  "$CDX" delete -y d: >/dev/null 2>&1 && fail "deleted the drive"; [ -f "$CLOUD/c" ] || fail "LOST A FILE"
}
t_logout() {
  echo x > "$CLOUD/x"; start; cat "$MNT/x" >/dev/null; local v m; v=$(find "$CDX_HOME/cache/vfs" -name x); m=${v/\/vfs\//\/vfsMeta\/}; [ -f "$v" ] && [ -f "$m" ] || fail "no copy to start with"
  "$CDX" down d >/dev/null; sed -i.bak 's/"Dirty": *false/"Dirty":true/' "$m"
  "$CDX" logout d | grep -q "were kept" || fail "should say what it kept"; [ -f "$v" ] || fail "DELETED A FILE THAT WAS NEVER UPLOADED"
  sed -i.bak 's/"Dirty": *true/"Dirty":false/' "$m"; rm -f "$m.bak"
  "$CDX" login local --name d --root "$CLOUD" >/dev/null || fail login; "$CDX" logout d >/dev/null || fail logout
  [ ! -e "$v" ] && [ ! -e "$m" ] || fail "copies stayed"; [ -f "$CLOUD/x" ] || fail "LOST THE ONLINE FILE"
}
t_signin() {
  # The keys are made up: the sign-in only has to wait for a browser.
  local port='(exec 3<>/dev/tcp/127.0.0.1/53682) 2>/dev/null'
  eval "$port" && { echo "skipped: a real sign-in is waiting"; return; }
  "$CDX" login google --name one --client-id x --client-secret y --no-browser 2>"$HOMEDIR/one" & local one=$!
  wait_for 20 "$port"
  "$CDX" --json login google --name two --client-id x --client-secret y --no-browser 2>"$HOMEDIR/two" & local two=$!
  wait_for 20 '! kill -0 '$one' 2>/dev/null'; grep -q "another sign-in" "$HOMEDIR/one" || fail "the old one did not say why"
  wait_for 20 'grep -q "[?&]state=" "$HOMEDIR/two"'; eval "$port" || fail "the new one is not waiting"
  # The app is closed: its sign-in must not stay behind.
  kill $two; wait $two 2>/dev/null
  (trap '' TERM; "$CDX" --json login google --name three --client-id x --client-secret y --no-browser 2>"$HOMEDIR/three" & sleep 3)
  wait_for 20 "! $port"; grep -q "app was closed" "$HOMEDIR/three" || fail "left behind"
  [ -z "$(grep '^\[' "$CDX_HOME/accounts.conf" | grep -v two)" ] || fail "unfinished accounts stayed"
}
t_copy() {
  C2="$HOMEDIR/cloud2"; mkdir -p "$C2" "$CLOUD/p/sub"; echo 1 > "$CLOUD/p/1"; echo 2 > "$CLOUD/p/sub/2"; echo f > "$CLOUD/f"; start
  "$CDX" login local --name e --root "$C2" --folder "$HOMEDIR/two" >/dev/null || fail login2
  "$CDX" copy d:f e:in >/dev/null || fail "copy file"
  [ "$(cat "$C2/in/f")" = f ] || fail "file not copied"
  "$CDX" copy d:p e:in 2>&1 | grep -q "copy -r" || fail "folder without -r"
  "$CDX" copy -r d:p e:in | grep -q "Copied 2 files" || fail "copy -r"
  [ "$(cat "$C2/in/p/1" "$C2/in/p/sub/2" | tr -d "\n")" = 12 ] || fail "folder not copied"
  "$CDX" copy -r d:p e:in | grep -q "Copied 0 files" || fail "repeat should skip"
  sleep 1.1; echo other > "$C2/in/f"
  "$CDX" copy d:f e:in 2>&1 | grep -q "overwrite" || fail "no clash warning"
  [ "$(cat "$C2/in/f")" = other ] || fail "OVERWROTE A DIFFERENT FILE"
  "$CDX" copy --overwrite d:f e:in >/dev/null; [ "$(cat "$C2/in/f")" = f ] || fail overwrite
  echo fresh > "$MNT/fresh"; "$CDX" copy "$MNT/fresh" "$HOMEDIR/out" >/dev/null || fail "copy to computer"
  [ "$(cat "$HOMEDIR/out/fresh")" = fresh ] || fail "missed a new file"
  ls "$MNT" >/dev/null; "$CDX" copy e:in/f d:new >/dev/null; wait_for 10 '[ -f "$MNT/new/f" ]'
  "$CDX" copy -r d:p d:p/sub 2>&1 | grep -q "into itself" || fail recursion
  "$CDX" copy d:f typo:x 2>&1 | grep -q "no account" || fail "typo made a local folder"
}
t_migrate() {
  local C2="$HOMEDIR/cloud2" pid part a b id; mkdir -p "$C2" "$CLOUD/p/sub/deep" "$CLOUD/p/empty"
  head -c 30000000 /dev/urandom > "$CLOUD/p/big.bin"; echo 1 > "$CLOUD/p/1"; echo 2 > "$CLOUD/p/sub/deep/2"; : > "$CLOUD/p/zero"; echo f > "$CLOUD/f"
  export CDX_DEV_RATE=2500000; start
  "$CDX" login local --name e --root "$C2" --folder "$HOMEDIR/two" >/dev/null || fail login2
  trap '"$CDX" down >/dev/null 2>&1' EXIT
  state() { "$CDX" --json migrate status | grep -o '"state":"[a-z]*"' | tail -1; }
  "$CDX" migrate d:p e:in 2>&1 | grep -q "migrate -r" || fail "folder without -r"
  "$CDX" migrate -r d:p d:x 2>&1 | grep -q "same drive" || fail "same drive"
  "$CDX" migrate -r "$CLOUD/p" e: 2>&1 | grep -q "between two drives" || fail "from this computer"
  (cd "$CLOUD" && find . -type f -exec cksum {} + | sort) > "$HOMEDIR/originals"
  "$CDX" migrate -r -b d:p e:in | grep -q "background" || fail start
  "$CDX" migrate -r -b d:p e:in 2>&1 | grep -q "already exists" || fail "same move twice"
  # Killed in the middle of the large file, it goes on where it was.
  wait_for 20 '[ "$(cat "$C2.parts"/* 2>/dev/null | wc -c)" -gt 3000000 ]'; part=$(ls "$C2.parts"/*)
  "$CDX" activity e | grep -q "moving d:p here" || fail "not in the activity: $("$CDX" activity)"
  "$CDX" logout d 2>&1 | grep -q "part of a move" || fail "signed out during a move"
  pid=$(ps -axo pid=,command= | grep "[s]erve e" | grep -F "$CDX" | awk '{print $1}' | head -1)
  for p in $(ps -axo pid=,command= | grep "[s]erve e$" | awk '{print $1}'); do
    if [ "$(uname)" = Linux ]; then tr '\0' '\n' < /proc/$p/environ | grep -qxF "CDX_HOME=$CDX_HOME" && pid=$p; else ps eww -o command= -p "$p" | grep -qF "CDX_HOME=$CDX_HOME" && pid=$p; fi
  done
  kill -9 "$pid"; sleep 0.5; a=$(wc -c < "$part")
  "$CDX" migrate status | grep -q "Waits for its drive" || fail "not shown as stopped"
  (umount -f "$HOMEDIR/cdx-two" || fusermount3 -uz "$HOMEDIR/cdx-two") >/dev/null 2>&1
  "$CDX" up e >/dev/null || fail "up again"; sleep 0.7; b=$(wc -c < "$part"); [ "$b" -ge "$a" ] || fail "STARTED THE FILE AGAIN ($a, $b)"
  id=$("$CDX" --json migrate status | grep -o '"id":"[^"]*"' | cut -d'"' -f4)
  "$CDX" migrate pause "$id" >/dev/null || fail pause; [ "$(state)" = '"state":"paused"' ] || fail "not paused"
  "$CDX" migrate continue "$id" >/dev/null || fail continue
  # Without a connection it waits, and goes on by itself.
  touch "$C2.offline"; wait_for 20 '[ "$(state)" = "\"state\":\"waiting\"" ]'; a=$(wc -c < "$part")
  "$CDX" migrate status | grep -q "internet connection" || fail "no reason given"
  rm "$C2.offline"
  wait_for 80 '[ "$(state)" = "\"state\":\"done\"" ]'
  diff -r "$CLOUD/p" "$C2/in/p" || fail "NOT THE SAME"; [ -d "$C2/in/p/empty" ] || fail "empty folder missing"
  [ -z "$(ls "$C2.parts")" ] || fail "parts left behind"
  "$CDX" migrate status | grep -q "4 of 4 files" || fail "wrong count: $("$CDX" migrate status)"
  "$CDX" migrate cancel "$id" >/dev/null; [ -z "$(ls "$CDX_HOME/moves")" ] || fail "journal stayed"
  # Different files stay as they are, on both sides.
  echo other > "$C2/in/p/1"; "$CDX" migrate -r d:p e:in > "$HOMEDIR/out" 2>&1 && fail "a clash is no success"
  grep -q "different file with this name" "$HOMEDIR/out" || fail "no clash warning: $(cat "$HOMEDIR/out")"
  [ "$(cat "$C2/in/p/1" "$CLOUD/p/1" | tr '\n' ' ')" = "other 1 " ] || fail "LOST A DIFFERENT FILE"
  cmp "$C2/in/p/sub/deep/2" <(echo 2) || fail "LOST A FILE"
  "$CDX" migrate --overwrite d:p/1 e:in/p >/dev/null || fail "one file"
  [ "$(cat "$C2/in/p/1")" = 1 ] || fail "single file"
  "$CDX" migrate -r -b d: e:all >/dev/null; wait_for 20 '[ "$(cat "$C2/all/f" 2>/dev/null)" = f ]' # a whole drive
  # A move that an older version was asked to delete after: it no longer does.
  id=$("$CDX" --json migrate -r d:p e:old | grep -o '"id": *"[^"]*"' | cut -d'"' -f4); "$CDX" migrate pause "$id" >/dev/null 2>&1; "$CDX" down e >/dev/null
  sed -i.b 's/"state": *"[a-z]*"/"state":"paused","deleteSource":true/' "$CDX_HOME/moves/$id.json" && grep -q deleteSource "$CDX_HOME/moves/$id.json" || fail "no old move"
  "$CDX" up e >/dev/null; "$CDX" migrate continue "$id" >/dev/null || fail "old move"; wait_for 80 'diff -r "$CLOUD/p" "$C2/old/p"'; sleep 1
  "$CDX" migrate -r --delete-source d:p e:x >/dev/null 2>&1 && fail "the option to delete is back"
  (cd "$CLOUD" && find . -type f -exec cksum {} + | sort) | diff "$HOMEDIR/originals" - || fail "MIGRATE CHANGED THE ORIGINALS"; [ -d "$CLOUD/p/empty" ] || fail "MIGRATE DELETED A FOLDER"
}
t_pause() {
  local C2="$HOMEDIR/cloud2"; mkdir -p "$C2" "$CLOUD/k"; echo o > "$CLOUD/online"; start
  "$CDX" pause --for 0s 2>&1 | grep -q "such as" || fail "a pause of no time"
  "$CDX" pause d | grep -q "d is paused" || fail pause
  "$CDX" status | grep -q "paused until you resume" || fail "status: $("$CDX" status)"
  "$CDX" sync d 2>&1 | grep -q "cdx resume d" || fail "sync should say it is paused"
  # Everything waits.
  echo new > "$MNT/new"; echo k > "$CLOUD/k/f"; "$CDX" keep d:k >/dev/null
  "$CDX" ls d: >/dev/null; echo c > "$CLOUD/fromcloud"
  sleep 9
  [ ! -s "$CLOUD/new" ] || fail "UPLOADED DURING THE PAUSE"
  [ "$(status_of k/f)" = online ] || fail "downloaded during the pause"
  "$CDX" logout d 2>&1 | grep -q "cdx resume d" || fail "signed out with changes waiting"
  # It lasts over a restart.
  "$CDX" down d >/dev/null; "$CDX" up d >/dev/null || fail up
  sleep 7; [ ! -s "$CLOUD/new" ] || fail "UPLOADED AFTER A RESTART"
  [ "$(cat "$MNT/new")" = new ] || fail "LOST A NEW FILE"
  "$CDX" --json activity | grep -q '"paused":true,"pausedUntil":null' || fail "not in the activity: $("$CDX" --json activity)"
  "$CDX" resume >/dev/null || fail resume
  wait_for 20 '"$CDX" ls d: | grep -q fromcloud' || fail "a new online file is not seen after the pause"
  wait_for 16 '[ "$(cat "$CLOUD/new")" = new ]'; wait_for 60 '[ "$(status_of k/f)" = local ]'
  "$CDX" status | grep -q paused && fail "still paused"
  # A pause with an end ends by itself, and moves wait for it.
  export CDX_DEV_RATE=2000000; head -c 12000000 /dev/urandom > "$CLOUD/big"
  "$CDX" login local --name e --root "$C2" --folder "$HOMEDIR/two" >/dev/null && "$CDX" up e >/dev/null || fail second
  trap '"$CDX" down >/dev/null 2>&1' EXIT
  "$CDX" migrate -b d:big e: >/dev/null || fail migrate
  wait_for 20 '[ "$(cat "$C2.parts"/* 2>/dev/null | wc -c)" -gt 1000000 ]'
  "$CDX" pause e --for 5s >/dev/null || fail "pause for a time"
  "$CDX" --json migrate status | grep -q '"state":"held"' || fail "the move goes on: $("$CDX" migrate status)"
  local a b; a=$(cat "$C2.parts"/* | wc -c); sleep 2; b=$(cat "$C2.parts"/* | wc -c); [ "$a" = "$b" ] || fail "the move still sends"
  wait_for 40 'cmp -s "$CLOUD/big" "$C2/big"'
  # The drive that is read counts as well, for moves and copies.
  cp "$CLOUD/big" "$CLOUD/big2"; "$CDX" migrate -b d:big2 e: >/dev/null || fail migrate2
  "$CDX" pause d >/dev/null; wait_for 10 '"$CDX" --json migrate status | grep -q "\"state\":\"held\""'
  "$CDX" copy d:online "$HOMEDIR/out" 2>&1 | grep -q "cdx resume d" || fail "copied from a paused drive"
  "$CDX" resume >/dev/null; wait_for 40 'cmp -s "$CLOUD/big2" "$C2/big2"'
}
t_menu() {
  echo hi > "$CLOUD/here"; echo hi > "$CLOUD/it's a \"file\".txt"; start; cat "$MNT/"*.txt >/dev/null; sleep 6
  "$CDX" menu status | grep -q "are on" || fail "sign-in should add the menu"
  if [ "$(uname)" = Darwin ]; then
    for w in "$HOME/Library/Services/"*.workflow/Contents/*; do plutil -lint "$w" >/dev/null || fail "bad $w"; done
    plutil -extract actions.0.action.ActionParameters.COMMAND_STRING raw "$HOME/Library/Services/cdx Free Up Space.workflow/Contents/document.wflow" > "$HOMEDIR/s" || fail script
    sh "$HOMEDIR/s" "$MNT/"*.txt | grep -q "Freed 3" || fail "menu action"
  else
    "$HOME/.local/share/nautilus/scripts/cdx/Free Up Space" "$MNT/"*.txt | grep -q "Freed 3" || fail "menu action"
    [ -f "$HOME/.local/share/kio/servicemenus/cdx.desktop" ] || fail kde
    [ -s "$HOME/.local/share/icons/hicolor/scalable/emblems/emblem-cdx-online.svg" ] || fail "marker icons"
    for m in nautilus nemo caja; do python3 -m py_compile "$HOME/.local/share/$m-python/extensions/cdx_markers.py" || fail "$m markers"; done
    rm -r "$HOME/.local/share/"*-python/extensions/__pycache__
    if python3 -c "import gi" 2>/dev/null; then
      cat "$MNT/here" >/dev/null; wait_for 20 '[ "$(status_of here)" = local ]'
      for m in nautilus nemo caja; do
        python3 "$HERE/markers.py" "$HOME/.local/share/$m-python/extensions/cdx_markers.py" "$MNT" "here=local" "it's a \"file\".txt=online" || fail "$m marks"
      done
    else echo "note  no python3-gi: marks not checked"; fi
  fi
  "$CDX" menu off | grep -q "are off" || fail off
  [ -z "$(find "$HOME/Library/Services" "$HOME/.local/share" "$HOME/.config/caja" -name "*cdx*" 2>/dev/null)" ] || fail "menu left files behind"
}
t_busy() {
  [ "$(uname)" = Linux ] || return 0
  echo hi > "$CLOUD/a"; start
  (cd "$MNT" && exec sleep 60) & local p=$!; sleep 0.5
  "$CDX" down d >/dev/null; mounted "$MNT" && fail "still mounted"
  "$CDX" up d >/dev/null || fail "could not start after stopping while in use"
  [ "$(cat "$MNT/a")" = hi ] || fail "unreadable"
  kill $p
}
t_activity() {
  head -c 40000000 /dev/urandom > "$CLOUD/big.bin"; head -c 400000000 /dev/zero > "$CLOUD/film.mp4"; start
  "$CDX" activity --watch > "$HOMEDIR/act" & local p=$!
  cat "$MNT/big.bin" >/dev/null; cp "$CLOUD/big.bin" "$MNT/up.bin"
  wait_for 30 '"$CDX" activity | grep -q "uploaded up.bin"'
  "$CDX" activity | grep -q "downloaded big.bin" || fail "download not listed: $("$CDX" activity)"
  "$CDX" --json activity | grep -q '"direction":"up"' || fail json
  # Part of a big file, as a video that is closed early, stays in the list too,
  # and jumping around in it does not push out what was finished before.
  for i in $(seq 0 5); do dd if="$MNT/film.mp4" of=/dev/null bs=1000 count=1 skip=$((i * 60000)) 2>/dev/null; done
  wait_for 30 '"$CDX" activity | grep -q "partly downloaded .*film.mp4"'
  [ "$("$CDX" activity | grep -c "film.mp4")" = 1 ] || fail "listed twice: $("$CDX" activity)"
  "$CDX" activity | grep -q " downloaded big.bin" || fail "pushed out: $("$CDX" activity)"
  "$CDX" --json activity | grep -q '"partial":true' || fail "partial json"
  kill $p; grep -q "nothing on the way" "$HOMEDIR/act" || fail watch
}
t_errors() {
  "$CDX" status 2>&1 | grep -q "no accounts yet" || fail "empty status"
  [ "$("$CDX" --json status)" = "[]" ] || fail "json empty"
  [ "$("$CDX" --json activity)" = "[]" ] || fail "json activity empty"
  "$CDX" login google 2>&1 | grep -q "client-id" || fail "missing key message"
  mkdir -p "$MNT"; echo mine > "$MNT/mine"
  "$CDX" login local --name d --root "$CLOUD" >/dev/null
  "$CDX" login local --root "$CLOUD" 2>&1 | grep -q "already used by the account d" || fail "same folder twice"
  "$CDX" login local --root "$CLOUD" --folder "$HOMEDIR/Mine" | grep -q "$HOMEDIR/cdx-Mine" || fail "prefix missing"
  "$CDX" ls d: 2>&1 | grep -q "cdx up d" || fail "not-running hint"
  "$CDX" up d 2>&1 | grep -q "not empty" || fail "mounted over user files"
  [ "$(cat "$MNT/mine")" = mine ] || fail "user file hidden"
}

run() {
  HOMEDIR="$BASE/$1"; CLOUD="$HOMEDIR/cloud"; MNT="$HOMEDIR/cdx-me@example.com-local"; export HOME="$HOMEDIR" CDX_HOME="$HOMEDIR/c"
  mkdir -p "$CLOUD"
  trap '"$CDX" down d >/dev/null 2>&1' EXIT
  "t_$1"
}
tests=${TESTS:-"free open_file look write keep rename limit restart versions delete logout signin copy migrate pause menu busy activity errors"}
case $tests in *versions*) command -v go >/dev/null && for v in 0.1.0 0.2.0; do (cd "$HERE/.." && CGO_ENABLED=0 go build -ldflags "-X main.version=$v" -o "$BASE/cdx-$v" .) || exit 1; done ;; esac
for t in $tests; do ( run "$t" ) > "$BASE/$t.log" 2>&1 & eval "p_$t=$!"; done
bad=0
for t in $tests; do
  if eval "wait \$p_$t"; then echo "ok    $t"; else bad=1; echo "FAIL  $t"; sed 's/^/      /' "$BASE/$t.log"; tail -5 "$BASE/$t/c/run/d.log" 2>/dev/null | sed 's/^/      log: /'; fi
done
if mount | grep -qF "$BASE"; then echo "FAIL  leftover mounts"; exit 1; fi
[ $bad = 0 ] && rm -rf "$BASE"
exit $bad
