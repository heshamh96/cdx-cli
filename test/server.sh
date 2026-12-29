#!/bin/bash
# cdx on a server: a user who only logs in over SSH, and a drive that starts
# before anyone does. Needs sudo and an SSH server; made for the release build.
#   test/server.sh <cdx program>
set -euo pipefail
sudo useradd -m -s /bin/bash cdxsrv
sudo install -m 755 "$1" /usr/local/bin/cdx
ssh-keygen -q -t ed25519 -N "" -f key
sudo install -d -m 700 -o cdxsrv /home/cdxsrv/.ssh
sudo install -m 600 -o cdxsrv key.pub /home/cdxsrv/.ssh/authorized_keys
sudo systemctl start ssh
on() { ssh -i key -o StrictHostKeyChecking=accept-new -o BatchMode=yes cdxsrv@localhost "$@"; }
on 'mkdir cloud && echo hello > cloud/a.txt && CDX_DEV=1 cdx login local --name srv --root ~/cloud'
on 'cdx autostart srv on' | tee said
grep -q "also before you log in" said
on 'loginctl show-user cdxsrv -p Linger' | grep -qx Linger=yes
id=$(id -u cdxsrv)
# As after a restart of the computer: nobody is logged in, and the user's
# programs start anew.
sudo loginctl terminate-user cdxsrv || true
sleep 3
# Ubuntu 24.04 often hangs here, also without cdx: its dbus.socket and
# gpg-agent-ssh.socket both call systemctl, and wait forever. So the second is
# kept off, and a hang before cdx was started gets another try.
sudo systemctl --global mask gpg-agent-ssh.socket
for i in 1 2 3 4 5; do
  sudo timeout 20 systemctl restart "user@$id" && break
  echo "the user's programs did not start, try $i"
  if [ "$i" = 5 ] || pgrep -u cdxsrv -x cdx; then
    sudo journalctl --no-pager -o short-precise -n 80 "_UID=$id" + "UNIT=user@$id.service"
    sudo ps -u cdxsrv -o pid,stat,wchan:30,etime,args; sudo cat /home/cdxsrv/.config/cdx/run/srv.log; exit 1
  fi
  sudo systemctl kill -s KILL "user@$id" || true; sleep 1; sudo systemctl reset-failed "user@$id" || true
done
for i in $(seq 40); do
  folder=$(sudo ls /home/cdxsrv | grep '^cdx-' || true)
  sudo grep -q " /home/cdxsrv/$folder " /proc/mounts && [ -n "$folder" ] && break
  [ "$i" = 40 ] && { sudo -u cdxsrv XDG_RUNTIME_DIR=/run/user/$id systemctl --user status cdx-srv; exit 1; }
  sleep 0.5
done
[ "$(who | grep -c cdxsrv)" = 0 ]
[ "$(on "cat $folder/a.txt")" = hello ]
on "echo new > $folder/b.txt; for i in \$(seq 30); do [ -f cloud/b.txt ] && exit; sleep 1; done; exit 1"
# Killed, it comes back, although the old mount is still there.
on 'systemctl --user kill -s KILL cdx-srv; sleep 1; for i in $(seq 40); do cat cdx-*/a.txt 2>/dev/null && exit; sleep 1; done; exit 1' | grep -q hello
# A folder with one of its files here is marked as partly here, from the top.
on 'mkdir -p cloud/Top/Sub && echo 1 > cloud/Top/Sub/one && echo 2 > cloud/Top/Sub/two && cdx sync srv && cdx download srv:Top/Sub/one'
for i in $(seq 10); do on 'cdx ls srv; cdx ls srv:Top' > marks; [ "$(grep -c "^partial .*Top" marks)" = 2 ] && break; [ "$i" = 10 ] && { cat marks; exit 1; }; sleep 1; done
echo "server test passed"
