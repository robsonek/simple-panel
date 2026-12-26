#!/bin/sh
# Managed by simple-panel; changes are overwritten.
# The units of programs start this as the user of the site: run NAME LOG
#
# It is the first process of a namespace, and the only one that is told to end. It passes that on to
# one process alone: a program such as Horizon ends its own processes once they have finished what they
# are doing, and loses that work if they all get the signal at once. Every process whose parent has ended
# comes to the first one, and the shell clears it away while it waits.
#
# It needs nothing of the panel, so programs go on after that was removed, and an update of the panel
# has no reason to restart them.

# First of all: the kernel does not deliver a signal to the first process of a namespace that has not
# asked for it, and a restart can come right after the start. program-end.sh waits for this.
child='' asked='' again='' code='' target=''
trap 'asked=1 again=1; [ -z "$child" ] || [ -n "$target" ] || tell "$child" 2>/dev/null' TERM

# catches tells whether a process has asked for the signal to end, which is 15.
catches() {
	while read -r name value; do
		[ "$name" = SigCgt: ] || continue
		value=${value#????????} # sixteen digits, and the shell takes no number that is so large
		[ $((0x$value & 0x4000)) != 0 ]
		return
	done <"/proc/$1/status"
	return 1
}

# first finds the first process that another one has started and that is still there. The file does not end
# with a newline, so "read" always fails.
first() {
	kid=''
	for thread in "/proc/$1/task"/*; do
		read -r kid _ <"$thread/children"
		[ -z "$kid" ] || return 0
	done
	return 1
}

# tell asks a process to end. One that has not asked for the signal would just be gone, such as a shell that
# waits for the program, because it has another command to run after it, or runs it again and again. So
# the first process below it is meant that knows what to do, or the last one. Those above go at once, before
# they can begin anything else. The program does not go with them: it comes to this script.
tell() {
	target=$1 above=''
	while ! catches "$target" && first "$target"; do
		above="$above $target" target=$kid
	done
	for pid in $above "$target"; do
		kill -TERM "$pid"
	done
}

# rest waits for the one that was told, and then for what else is left, such as a second program in the same
# command. What only reads the output of the first one ends by itself.
rest() {
	told=" $shortens "
	while :; do
		while [ -n "$target" ] && kill -0 "$target"; do sleep 0.3; done
		told="$told$target "
		left && sleep 1 && left || return
		told="$told$next "
		tell "$next"
		# One that does not catch it has ended, or never will.
		catches "$target" || target=''
	done
}

# left finds a process that has come to this script and was not told yet.
left() {
	read -r all </proc/1/task/1/children
	for next in $all; do
		case $told in
		*" $next "*) ;;
		*) return 0 ;;
		esac
	done
	return 1
}

user=$(id -un) || exit 1
command=$(cat "/etc/simple-panel/programs/$user/$1.command") || exit 1
log=$2
cd "$HOME" || exit 1

# The log is opened here and not by systemd, because the site can change it. It cannot make a file
# there, so both are there already. The site can have taken away their mode. A log that cannot be
# written is no reason to go without the program.
chmod 0640 "$log" "$log.1" 2>/dev/null
true >>"$log" 2>/dev/null || log=/dev/null

# It is also shortened here, and not by logrotate, which is root: the site can make a file that looks
# as if it had many terabytes, and logrotate would copy it for hours, while the logs of all others
# wait. What is written between these two commands is lost.
most=10485760 shortens=''
if [ "$log" != /dev/null ]; then
	while :; do
		if [ "$(stat -c %s "$log")" -gt "$most" ]; then
			tail -c "$most" "$log" >"$log.1"
			: >"$log"
		fi
		sleep 60
	done >/dev/null 2>&1 &
	shortens=$!
fi

[ -z "$asked" ] || exit 0
# A shell has what it starts in the background ignore two signals, which would be passed on.
/usr/bin/env -i --default-signal=INT,QUIT HOME="$HOME" USER="$user" LANG=C.UTF-8 \
	PATH="/etc/simple-panel/bin/$user:/usr/local/bin:/usr/bin:/bin" \
	/bin/bash -c -- "$command" >>"$log" 2>&1 &
child=$!
[ -z "$asked" ] || [ -n "$target" ] || tell "$child" 2>/dev/null
# A signal ends "wait" before the command has ended. If both come at the same moment, the shell has
# told the result already, and says 127 the next time.
while :; do
	again=''
	wait "$child"
	now=$?
	[ "$now" = 127 ] && [ -n "$code" ] && break
	code=$now
	[ -n "$again" ] || break
done
# However it has ended after it was asked to, that is no error.
if [ -n "$asked" ]; then
	rest 2>/dev/null
	exit 0
fi
exit "$code"
