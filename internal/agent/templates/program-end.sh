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

stop() {
	[ -n "$MAINPID" ] || exit 0 # it has ended by itself
	[ -d /run/simple-panel-programs ] || mkdir -m 700 /run/simple-panel-programs
	: >"$state.asked"
	/usr/bin/systemctl kill --kill-whom=main --signal=TERM "$unit"
	# This waits for the end itself. If systemd did, it would often kill the program right after the
	# signal: because of PrivatePIDs, it does not always take it for its child.
	uptime
	last=$((now + $1 * 60)) down=''
	while kill -0 "$MAINPID" 2>/dev/null; do
		uptime
		# The server may have begun to go down long after this. systemd would wait for half an hour,
		# and then end everything at once, MariaDB included.
		if [ -z "$down" ] && [ "$(/usr/bin/systemctl is-system-running)" = stopping ]; then
			down=$((now + 10 * 60))
			[ "$last" -le "$down" ] || last=$down
		fi
		if [ "$now" -ge "$last" ]; then
			# It is the first process of its namespace, so all others go with it.
			/usr/bin/systemctl kill --kill-whom=main --signal=KILL "$unit"
			exit
		fi
		/usr/bin/timeout 10 /usr/bin/tail --sleep-interval=0.3 --pid="$MAINPID" --follow /dev/null
	done
}

# What systemd knows about a run is gone with the next one, so this keeps it for the page, until the
# server starts again.
note() {
	if [ -e "$state.asked" ]; then
		rm -f "/run/simple-panel-programs/${unit:?}.asked"
		exit 0
	fi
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
	began=0 ended=0 at=0 how=0 status=0
	for word in $(/usr/bin/systemctl show --timestamp=unix --property=ExecMainStartTimestampMonotonic,ExecMainExitTimestampMonotonic,ExecMainExitTimestamp,ExecMainCode,ExecMainStatus -- "$unit"); do
		case $word in
		ExecMainStartTimestampMonotonic=*) began=${word#*=} ;;
		ExecMainExitTimestampMonotonic=*) ended=${word#*=} ;;
		ExecMainExitTimestamp=*) at=${word#*=@} ;;
		ExecMainCode=*) how=${word#*=} ;;
		ExecMainStatus=*) status=${word#*=} ;;
		esac
	done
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
