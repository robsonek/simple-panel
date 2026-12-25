#!/bin/sh
# Managed by simple-panel; changes are overwritten.
#
# The table of cron starts this as root for a job that may overlap: start sp-cron-USER-ID
#
# It starts the first of the ten instances of that unit that does not run. If all of them do, it
# writes down when that was. It needs nothing of the panel, so jobs go on without it.
#
# The lock keeps two starts from taking the same instance. The agent waits for it after it has
# changed the table, and before it stops the runs of a job: a start that has begun is over then, and
# one that comes later finds that the table does not name the job any more. Only root can open the
# file, so no site can hold up its own jobs or the agent.
job=$1
id=${job##*-}
user=${job#sp-cron-}
user=${user%-*}
full=/etc/simple-panel/cron/$user/$id.skipped

# The name of a job can be the beginning of that of another one, or of the unit that this one has if
# it no longer overlaps.
wanted() {
	/usr/bin/grep -qs -e "/start $job\$" -e "/start $job " "/etc/cron.d/sp-$user"
}

wanted || exit 0
umask 077
# Whoever had the lock before may have deleted the file. A lock on one without a name is of no use,
# because nobody else finds it.
tries=5
while :; do
	exec 9>>"$full" || exit 1
	/usr/bin/flock --timeout 50 9 || exit 1
	[ "$full" -ef /proc/self/fd/9 ] && break
	tries=$((tries - 1))
	[ "$tries" -gt 0 ] || exit 1
done
if ! wanted; then
	# The agent may have deleted the file before this one has made it again.
	[ -s "$full" ] || /usr/bin/rm -f "$full"
	exit 0
fi

slot=1
while [ "$slot" -le 10 ]; do
	unit=$job@$slot.service
	state=$(/usr/bin/systemctl show --property=ActiveState,Job -- "$unit") || exit 1
	case $state in
	*Job=[1-9]*) ;; # it is about to start or to stop
	*ActiveState=inactive* | *ActiveState=failed*)
		# As for every unit, a start ends what is known about earlier failures.
		/usr/bin/systemctl reset-failed "$job@*.service"
		exec /usr/bin/systemctl start --no-block "$unit"
		;;
	esac
	slot=$((slot + 1))
done
/usr/bin/date +%s >"$full"
