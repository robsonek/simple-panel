#!/bin/sh
# Managed by simple-panel; changes are overwritten.
# The units of programs start this as the user of the site: run NAME LOG
#
# It is the first process of a namespace, and the only one that is told to end. It passes that on to
# one process alone: a program such as Horizon ends its own processes once they have finished what they
# are doing, and loses that work if they all get the signal at once. Every process whose parent has ended
# comes to the first one, and the shell clears it away while it waits.
#
# A signal can come while the action for another one runs. After that, the shell has forgotten how the last command has
# ended, so nothing that a trap does in this process may ask for that: no "if", "while", "&&", "||", "!" or bare "return". See
# finish, and halt for the one exception.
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
child='' asked='' again='' code='' target='' told=0
trap 'asked=1 again=1; finish' TERM
# watch sends this for a pause, and any process of the site can.
trap 'again=1; halt' USR1

place=${2%.log}
paused() { [ -s "$place.pause" ]; }

# say writes down how the program is: "begins" before the look whether it is paused, "runs", "ends" once it was
# asked to, and "paused". Whoever begins a pause writes that and then reads this. So either he sees that a command
# begins, or this script sees the pause. It is written over what is there, in one step and always as long: whoever
# reads it must not find an empty file in between.
say() { printf '%-7s\n' "$1" 2>/dev/null 1<>"$place.state"; }

# finish asks the command to end, if it runs and was not asked yet. Some programs take a second TERM for "at once".
#
# A second signal can come at any moment in here, and does the same in the middle of the first one. dash then goes on
# with the status from before the first signal: what was true can count as false, and the other way round. "case" asks
# for no status, and counts and looks in one step. What has to ask is done by ask, in a process of its own.
#
# Without a target, ask has told nobody: a signal has ended it before it ignored them, or there was no room for one more
# process, for which dash would end this script without "command eval". So it is tried again, but not for ever, because
# the site could go on ending it. Then the first process of the command is told. If that is a shell, it ends, and rest
# tells what it has started. Only if the site kills ask between telling and printing is somebody told twice.
finish() {
	case $child in
	?*)
		case $((told += 1)) in
		1)
			say ends
			for _ in 1 2 3; do
				case $target in
				'') command eval 'target=$(ask 9>&-)' 2>/dev/null ;;
				esac
			done
			case $target in
			'')
				target=$child
				kill -TERM "$child" 2>/dev/null
				;;
			esac
			;;
		esac
		;;
	esac
}

# ask tells the command to end and prints whom it has told. The signals are for the script, but any process of the site
# can send them to this process too.
ask() {
	trap '' TERM USR1
	settle
	tell "$child"
	echo "$target"
}

# halt is finish for a pause, and must find one just as "paused" does. It has no process of its own for that, for which
# there may be no room, and it reads nothing: the site can write what it likes into this file.
#
# So it does ask for a status, but twice, for the one and the other. If a signal comes in between, each answer is either
# right or the status from before the first signal, which is the same for both. If there is no pause, that one cannot make
# both of them say that there is. If there is one, it can be missed here, but then the other signal has looked itself, or
# has told the command to end anyway.
halt() {
	some='' full=''
	[ -s "$place.pause" ] && some=1
	[ ! -s "$place.pause" ] || full=1
	case $some$full in
	11) finish ;;
	esac
}

# settle waits until the command has taken the place of the copy of this shell that is to become it. For a moment,
# that copy has the traps of this script, and a signal would be lost there. It has the same arguments for that long.
# There is no limit: it becomes the command or ends, and nobody would tell the command later. A process of the site can
# have any number of arguments, so only the start is read. That of this script is shorter.
arguments() { head -c 1000 "/proc/$1/cmdline"; }
mine=$(arguments $$)
settle() {
	while :; do
		its=$(arguments "$child")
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
	met=" $watches "
	while :; do
		while [ -n "$target" ] && kill -0 "$target"; do sleep 0.3; done
		met="$met$target "
		left && sleep 1 && left || return
		met="$met$next "
		tell "$next"
		# One that does not catch it has ended, or never will.
		catches "$target" || target=''
	done
}

# left finds a process that has come to this script and that rest has not met yet.
left() {
	read -r all </proc/1/task/1/children
	for next in $all; do
		case $met in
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
# The site can have made this one longer, and then "say" would leave the rest there.
[ ! -s "$place.state" ] || truncate -s 8 "$place.state" 2>/dev/null
# Before the lock is there: whoever finds that taken must not read here how the run before was.
say begins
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
		PHP_INI_SCAN_DIR=":/etc/simple-panel/bin/$user" \
		/bin/bash -c -- "$command" >>"$log" 2>&1 9>&- &
	child=$!
	[ "$told" != 0 ] || say runs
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
	if [ -z "$asked" ] && [ "$told" = 0 ] && ! paused; then
		exit "$code"
	fi
	child=''
	rest 2>/dev/null
	[ -z "$asked" ] || exit 0
	target='' code='' told=0
done
