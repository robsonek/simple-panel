#!/bin/sh
# Managed by simple-panel; changes are overwritten.
#
# sshd starts this as the user of a site for every session, whatever the client
# asks for, which is in SSH_ORIGINAL_COMMAND. The session has the usual file system, of
# which it can only change the directory and the log of the site. It sees no other site,
# no processes of others, not even of this script, no shared memory of others and nothing
# of D-Bus or the panel, and all of it ends with the connection. The slice of the user has
# the rules about ports and addresses. This needs no program of the panel, so
# that it also works when that was removed.
user=$(/usr/bin/id -un) || exit 1
uid=$(/usr/bin/id -u) || exit 1

# fail2ban believes what processes of ssh.service write to the journal, and
# blocks addresses for it. pam_systemd takes sessions out of that service.
if ! /usr/bin/grep -q "^0::/user\.slice/user-$uid\.slice/" /proc/self/cgroup; then
	if [ -e "/etc/systemd/system/user-$uid.slice.d/simple-panel-network.conf" ]; then
		echo "The network of this site is closed, and no session begins without the rules for that. The administrator of the server finds the reason on the dashboard of the panel, or libpam-systemd is not installed." >&2
	else
		echo "This server does not separate SSH sessions from its SSH service. Is libpam-systemd installed?" >&2
	fi
	exit 1
fi
# When memory runs out, sites have to go before nginx, MariaDB and the panel. A session
# can take this back, so those also have a value of their own that is lower than any here.
echo 500 >/proc/self/oom_score_adj
# As LimitNOFILE of PHP and the cron jobs. Nobody but root can raise it again.
# shellcheck disable=SC3045 # dash and bash know it
ulimit -Hn 16384 2>/dev/null # fails if it is lower already

bin=/etc/simple-panel/bin/$user # its php is the version of the site
programs=/etc/simple-panel/programs/$user # "simple-panel program" looks there which ones the site has
export PATH="$bin:/usr/local/bin:/usr/bin:/bin" SHELL=/bin/bash
export PHP_INI_SCAN_DIR=":$bin" # its mail.ini is about mail(), and the empty one is that of Debian

set -- --unshare-user --unshare-pid --unshare-ipc --die-with-parent --ro-bind / / --dev /dev --proc /proc

# enter_tmp goes to the temporary directory of the site, which PHP uses as well. The
# site can put links on the way there. What they lead to, such as /run/dbus, would be
# in the session under another name, although it is hidden below. So this fails if
# the directory is not really where it should be, or cannot be opened. Descriptors 3
# and 4 then stay with it, whatever takes its place. Without "command", the shell would
# end if exec fails.
enter_tmp() {
	home=$(cd "$HOME" && /usr/bin/pwd -P) || return
	(umask 077 && /usr/bin/mkdir -p "$home/.sp/tmp") 2>/dev/null
	cd "$home/.sp/tmp" 2>/dev/null && [ "$(/usr/bin/pwd -P)" = "$home/.sp/tmp" ] &&
		{ command exec 3<. 4<.; } 2>/dev/null
}
# The owner may have moved a directory to another disk and left a link, and bubblewrap mounts
# nothing on a link. So all that follows is about where the paths really lead.
# In the sandbox, files of root seem to belong to nobody. ssh refuses to read
# such files in ssh_config.d, so git could not reach any server.
# /run/lock and the sessions of PHP are open to everybody and would be shared with other sites.
for dir in /etc/simple-panel /etc/ssh/ssh_config.d /run/dbus /run/simple-panel /run/simple-panel-web /run/lock /var/lib/php/sessions \
	/home /root /run/user /run/ssh-unix-local /run/systemd/userdb /run/systemd/machine /run/systemd/oom; do
	dir=$(/usr/bin/readlink -f "$dir")
	[ ! -d "$dir" ] || set -- "$@" --tmpfs "$dir"
done
# After the directories above, because it can lead to a place within one of them.
tmp=$(/usr/bin/readlink -f /tmp)
var_tmp=$(/usr/bin/readlink -f /var/tmp)
# /tmp of the server shows the files of other sites.
if enter_tmp; then
	set -- "$@" --bind-fd 3 "$tmp" --bind-fd 4 "$var_tmp"
else
	set -- "$@" --tmpfs "$tmp" --tmpfs "$var_tmp"
fi
cd "$HOME" || cd /
# Services of systemd that answer everybody, see sandbox.tmpl.
for socket in /run/systemd/io.systemd.* /run/systemd/netif/io.systemd.*; do
	[ ! -S "$socket" ] || set -- "$@" --ro-bind /dev/null "$socket"
done
# A site can open its own directory to everybody, so the others must not be here at all.
# The logs of the others are closed anyway, but bubblewrap cannot mount anything below a
# directory that it may not read.
site=$(cd "$HOME" && /usr/bin/pwd -P) || exit 1
logs=$(/usr/bin/readlink -f /var/log/simple-panel)
log=$logs/sites/${HOME##*/}
set -- "$@" --tmpfs "${site%/*}" --bind "$site" "$site" --remount-ro "${site%/*}" \
	--tmpfs "$logs" --bind-try "$log" "$log" --remount-ro "$logs"
set -- "$@" --ro-bind-try "$bin" "$bin" --ro-bind-try "$programs" "$programs" --remount-ro /etc/simple-panel

# What system calls may do, see filter.go.
{ command exec 5</etc/simple-panel/ssh/filter; } 2>/dev/null || {
	echo "The rules for SSH sessions are missing on this server." >&2
	exit 1
}
set -- "$@" --seccomp 5

# Ctrl-C is for the command and not for bubblewrap, with which it would end at
# once.
trap '' INT QUIT TSTP
set -- "$@" -- /usr/bin/env --default-signal=INT,QUIT,TSTP

case ${SSH_ORIGINAL_COMMAND-} in
'') exec /usr/bin/bwrap "$@" /bin/bash --login ;;
# Without a shell, whose startup files could write into the transfer.
internal-sftp | internal-sftp\ * | /usr/lib/openssh/sftp-server | /usr/lib/openssh/sftp-server\ *)
	# The options are those of the Subsystem line in the configuration of sshd.
	program=${SSH_ORIGINAL_COMMAND%% *}
	set -f
	# shellcheck disable=SC2086 # each option is an argument
	exec /usr/bin/bwrap "$@" /usr/lib/openssh/sftp-server ${SSH_ORIGINAL_COMMAND#"$program"}
	;;
*) exec /usr/bin/bwrap "$@" /bin/bash -c -- "$SSH_ORIGINAL_COMMAND" ;;
esac
