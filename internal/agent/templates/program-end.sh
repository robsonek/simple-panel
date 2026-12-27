#!/bin/sh
# Managed by simple-panel; changes are overwritten.
# The units of programs start this as root and outside of the sandbox, when a program is to end and
# after it has ended: end stop UNIT MINUTES, and end note UNIT
#
# It opens no file of a site, and signals go through systemd, which cannot mistake another process for
# the one that is meant.
unit=${2:?}
state=/run/simple-panel-programs/$unit

uptime() {
	read -r now _ </proc/uptime
	now=${now%.*}
}

# tell_end keeps until when the program has, for the page: "PID TIME". The clock of the server can be set
# meanwhile, so all that is measured here goes by the time since its start.
tell_end() {
	uptime
	echo "$MAINPID $(($(date +%s) + last - now))" >"$state.until"
	known=$last
}

# catches tells whether the first process of the program asks for the signal to end, which is 15.
catches() {
	while read -r name value; do
		[ "$name" = SigCgt: ] || continue
		value=${value#????????} # sixteen digits, and the shell takes no number that is so large
		[ $((0x$value & 0x4000)) != 0 ]
		return
	done <"/proc/$MAINPID/status"
	return 1
}

stop() {
	[ -n "$MAINPID" ] || exit 0 # it has ended by itself
	[ -d /run/simple-panel-programs ] || mkdir -m 700 /run/simple-panel-programs
	echo "$MAINPID" >"$state.asked"
	# This waits for the end itself. If systemd did, it would often kill the program right after the
	# signal: because of PrivatePIDs, it does not always take it for its child.
	uptime
	own=$((now + $1 * 60)) down='' soon='' told='' known='' began=$now
	while kill -0 "$MAINPID" 2>/dev/null; do
		# It may have begun a moment ago, and then the signal would be lost, and the program would work
		# until its time is over. Nothing of the site runs before that. If it never asks for the signal,
		# whatever the reason, the limits below hold all the same.
		if [ -z "$told" ] && catches 2>/dev/null; then
			told=1
			/usr/bin/systemctl kill --kill-whom=main --signal=TERM "$unit"
		fi
		uptime
		# The site was disabled, maybe long after this has begun. If it is enabled again before that is over, the
		# program has its own time again.
		if [ ! -e "$state.soon" ]; then
			soon=''
		elif [ -z "$soon" ]; then
			soon=$((now + 30))
		fi
		# The server may have begun to go down long after this. systemd would wait for half an hour,
		# and then end everything at once, MariaDB included.
		if [ -z "$down" ] && [ "$(/usr/bin/systemctl is-system-running)" = stopping ]; then
			down=$((now + 10 * 60))
		fi
		last=$own
		for limit in $soon $down; do
			[ "$last" -le "$limit" ] || last=$limit
		done
		# Only now, so that nobody reads more than it has if one of these was so from the start.
		[ "$last" = "$known" ] || tell_end
		if [ "$now" -ge "$last" ]; then
			# It is the first process of its namespace, so all others go with it.
			/usr/bin/systemctl kill --kill-whom=main --signal=KILL "$unit"
			exit
		fi
		if [ -z "$told" ]; then
			pause=0.1
			[ $((now - began)) -lt 5 ] || pause=1
			sleep "$pause"
			continue
		fi
		pause=$((last - now))
		[ "$pause" -le 5 ] || pause=5
		/usr/bin/timeout "$pause" /usr/bin/tail --sleep-interval=0.3 --pid="$MAINPID" --follow /dev/null
	done
}

# What systemd knows about a run is gone with the next one, so this keeps it for the page, until the
# server starts again.
note() {
	began=0 ended=0 at=0 how=0 status=0 pid=0 asked=''
	for word in $(/usr/bin/systemctl show --timestamp=unix --property=ExecMainPID,ExecMainStartTimestampMonotonic,ExecMainExitTimestampMonotonic,ExecMainExitTimestamp,ExecMainCode,ExecMainStatus -- "$unit"); do
		case $word in
		ExecMainPID=*) pid=${word#*=} ;;
		ExecMainStartTimestampMonotonic=*) began=${word#*=} ;;
		ExecMainExitTimestampMonotonic=*) ended=${word#*=} ;;
		ExecMainExitTimestamp=@*) at=${word#*=@} ;;
		ExecMainCode=*) how=${word#*=} ;;
		ExecMainStatus=*) status=${word#*=} ;;
		esac
	done
	if [ -e "$state.asked" ]; then
		read -r asked <"$state.asked"
	fi
	rm -f "/run/simple-panel-programs/${unit:?}.asked" "/run/simple-panel-programs/${unit:?}.soon" "/run/simple-panel-programs/${unit:?}.until"
	# One that is left from another run says nothing about this one.
	[ "$asked" != "$pid" ] || exit 0
	[ "$began" != 0 ] || exit 0 # systemd could not start it, which it knows itself
	[ -d /run/simple-panel-programs ] || mkdir -m 700 /run/simple-panel-programs
	crashes=0 quick=0
	if [ -e "$state" ]; then
		while IFS='=' read -r name value; do
			case $name in
			crashes) crashes=$value ;;
			quick) quick=$value ;;
			esac
		done <"$state"
	fi
	if [ "$how" = 1 ] && [ "$status" = 0 ]; then
		quick=0
	else
		crashes=$((crashes + 1)) quick=$((quick + 1))
	fi
	if [ $((ended - began)) -ge 60000000 ]; then
		quick=0
		# The pauses between restarts grow with each one. A worker that ends itself every hour works
		# well, and is to start again after a second for ever.
		/usr/bin/systemctl reset-failed "$unit"
	fi
	printf 'crashes=%s\nquick=%s\nat=%s\nhow=%s\nstatus=%s\n' "$crashes" "$quick" "$at" "$how" "$status" >"$state.new" &&
		mv "$state.new" "$state"
}

case $1 in
stop) stop "$3" ;;
note) note ;;
esac
