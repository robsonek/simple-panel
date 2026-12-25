package web

// This file has nothing but text for people, who paste it into a terminal: the panel runs none of it.
// So internal/sysrun allows it to name a shell.
//
// All commands are one argument of "sudo sh". So sudo asks for a password only after the shell has read
// all of them, and what comes after the prompt cannot be taken for the password. What fails is taken
// back, also after Ctrl-C.

// Another program that sets the clock is turned on if the server has one, such as chrony. If none can
// be turned on, systemd-timesyncd is installed, which takes the place of one that somebody has masked.
// systemd-timedated goes on with the programs that were there when it was started, so it has to look
// again. apt waits for the daily updates, which can run at that moment.
const clockCommands = `sudo sh -c '
systemctl stop systemd-timedated
timedatectl set-ntp true || {
  apt-get install -y -o DPkg::Lock::Timeout=300 systemd-timesyncd &&
  systemctl stop systemd-timedated &&
  timedatectl set-ntp true
}'`

// A file that is there already is used, but only if nobody but root can ever have opened it: whoever
// has could go on reading the memory of others in it. Any other one is made anew. If mkswap finds too
// little space, it leaves a file that has taken all of it, and that must not stay. The line for fstab
// comes after an empty one, because the last line there may have no end.
const swapCommands = `sudo sh -c '
set -e; umask 077; f=/swapfile; made=; on=
undo() {
  if [ "$on" ]; then swapoff $f; fi
  if [ "$made" ]; then rm -f $f; fi
  if [ -e $f.old ]; then mv $f.old $f; fi
  rm -f /etc/fstab.new
  echo "This did not work, so the server is as it was before."
}
rm -f $f.old; trap undo EXIT; trap "exit 1" INT TERM HUP
cp -p /etc/fstab /etc/fstab.new
grep -q "^$f[[:space:]]" /etc/fstab || printf "\n$f none swap nofail 0 0\n" >>/etc/fstab.new
if ! grep -q "^$f " /proc/swaps; then
  if [ "$(stat -c "%u %a %F" $f 2>/dev/null)" = "0 600 regular file" ] && swapon $f 2>/dev/null; then
    on=1
  else
    if [ -e $f ]; then mv $f $f.old; fi
    if [ $(df --output=avail -BM / | tail -n 1 | tr -dc 0-9) -lt 4096 ]; then
      echo "The disk with / has less than 4 GB left."; exit 1
    fi
    made=1; mkswap --size 2G --file $f
    swapon $f; on=1
  fi
fi
mv /etc/fstab.new /etc/fstab
trap - EXIT; rm -f $f.old'`

// The configuration is tested first, as somebody without rights, because a mistake that is in another
// file since long ago would only show now. The lock is that of the backups, see databaseLock of the
// agent. systemd counts how often a service is started, and would leave MariaDB stopped after five
// times within ten seconds.
const poolCommands = `sudo sh -c '
set -e; umask 077; cd /etc/mysql/mariadb.conf.d; f=95-buffer-pool.cnf; restarted=
restart() { systemctl reset-failed mariadb; systemctl restart mariadb; }
undo() {
  rm -f $f $f.new
  if [ -e $f.old ]; then mv $f.old $f; fi
  if [ "$restarted" ]; then restart; fi
  echo "This did not work, so MariaDB is as it was before."
}
rm -f $f.old; if [ -e $f ]; then ln $f $f.old; fi
trap undo EXIT; trap "exit 1" INT TERM HUP
printf "[mariadbd]\ninnodb_buffer_pool_size = %dM\n" >$f.new
chmod 644 $f.new; mv $f.new $f
runuser -u nobody -- mariadbd --verbose --help >/dev/null
exec 9>>/run/simple-panel-mariadb.lock; flock 9
restarted=1; restart
trap - EXIT; rm -f $f.old'`
