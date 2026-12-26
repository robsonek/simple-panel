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
#
# The site can pause the program with "simple-panel program stop". There are two files next to the log for that,
# which the site cannot replace with something else, as with the log. As long as something is in PROGRAM.pause, the
# command does not run. This script writes into PROGRAM.state how it is, and keeps a lock on that file for as long
# as it runs.

# First of all: the kernel does not deliver a signal to the first process of a namespace that has not
# asked for it, and a restart can come right after the start. program-end.sh waits for this.
child='' asked='' again='' code='' target=''
trap 'asked=1 again=1; finish' TERM
# watch sends this for a pause, and any process of the site can.
trap 'again=1; ! paused || finish' USR1

place=${2%.log}
paused() { [ -s "$place.pause" ]; }

# say writes down how the program is: "begins" before the look whether it is paused, "runs", "ends" once it was
# asked to, and "paused". Whoever begins a pause writes that and then reads this. So either he sees that a command
# begins, or this script sees the pause.
say() { echo "$1" 2>/dev/null >"$place.state"; }

# finish asks the command to end, if it runs and was not asked yet.
finish() {
	[ -n "$child" ] && [ -z "$target" ] || return 0
	say ends
	settle 2>/dev/null
	tell "$child" 2>/dev/null
}

# settle waits until the command has taken the place of the copy of this shell that is to become it. For a moment,
# that copy has the traps of this script, and a signal would be lost there. The command can have the same name.
read -r mine <"/proc/$$/comm"
settle() {
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		read -r its <"/proc/$child/comm"
		[ "$its" = "$mine" ] || return 0
		sleep 0.1
	done
}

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
	told=" $watches "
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
# written is no reason to go without the program. The same goes for the files for a pause.
chmod 0640 "$log" "$log.1" "$place.pause" "$place.state" 2>/dev/null
true >>"$log" 2>/dev/null || log=/dev/null
# "simple-panel program" looks at the lock for a moment. If another process of the site has it, there is none.
if { command exec 9>>"$place.state"; } 2>/dev/null; then
	flock --timeout 5 9
fi

# watch has this script look at a pause, every two seconds, and shortens the log once a minute. That is done here,
# and not by logrotate, which is root: the site can make a file that looks as if it had many terabytes, and
# logrotate would copy it for hours, while the logs of all others wait. What is written between these two
# commands is lost.
most=10485760
watch() {
	turns=0
	while :; do
		if [ "$turns" = 0 ] && [ "$log" != /dev/null ] && [ "$(stat -c %s "$log")" -gt "$most" ]; then
			tail -c "$most" "$log" >"$log.1"
			: >"$log"
		fi
		turns=$(((turns + 1) % 30))
		sleep 2
		! paused || kill -USR1 $$
	done
}
watch >/dev/null 2>&1 9>&- &
watches=$!

while :; do
	say begins
	if paused; then
		say paused
		while [ -z "$asked" ] && paused; do
			sleep 2 9>&- &
			wait $! # and not for the end of a signal that comes meanwhile
		done
		[ -z "$asked" ] || exit 0
		continue
	fi
	[ -z "$asked" ] || exit 0
	# A shell has what it starts in the background ignore two signals, which would be passed on.
	/usr/bin/env -i --default-signal=INT,QUIT HOME="$HOME" USER="$user" LANG=C.UTF-8 \
		PATH="/etc/simple-panel/bin/$user:/usr/local/bin:/usr/bin:/bin" \
		/bin/bash -c -- "$command" >>"$log" 2>&1 9>&- &
	child=$!
	[ -n "$target" ] || say runs
	[ -z "$asked" ] || finish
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
	if [ -z "$asked$target" ] && ! paused; then
		exit "$code"
	fi
	child=''
	rest 2>/dev/null
	[ -z "$asked" ] || exit 0
	target='' code=''
done
