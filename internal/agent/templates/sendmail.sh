#!/bin/sh
# Managed by simple-panel; changes are overwritten.
#
# mail() of PHP starts this as the user of the site: sendmail --log FILE OPTIONS, with the mail as its input. It waits
# for the end of it, so one that never ends keeps the process of PHP for good.
#
# No program of a site gets the rights of another user, not even through one that brings them along. The sendmail of
# Postfix and that of the package sendmail need them to put a mail into their queue, and wait for them without end. Any
# other is started: some fail at once for the same reason, and some need no such right and really send, such as msmtp.
program=/usr/sbin/sendmail
log=''
if [ "${1-}" = --log ]; then
	log=${2-}
	shift 2
fi

# failed says why nothing was sent, where PHP writes its own errors and in the log of the site. PHP-FPM has that one as
# its stderr. The status must not be 75, which PHP takes for sent from version 8.5 on.
failed() {
	line="[$(LC_ALL=C /usr/bin/date -u '+%d-%b-%Y %H:%M:%S UTC')] mail() has sent nothing: $1. Have the site send its mails over SMTP, with the mail server of your provider."
	echo "$line" >&2
	if [ -n "$log" ] && ! [ /dev/stderr -ef "$log" ]; then
		{ echo "$line" >>"$log"; } 2>/dev/null
	fi
	exit 1
}

why=''
if [ ! -x "$program" ]; then
	why="this server has no program for that"
elif [ -e /usr/sbin/postdrop ] || [ "$(/usr/bin/readlink -f "$program")" = /usr/libexec/sendmail/sendmail ]; then
	why="a site cannot hand a mail to the mail server on this server"
fi
if [ -n "$why" ]; then
	/usr/bin/timeout 10 /usr/bin/cat >/dev/null # or a program that is still writing a large mail says something else
	failed "$why"
fi
# None of these has a queue that a site can write into, so one that wants to try again later has lost the mail.
/usr/bin/timeout --kill-after=10 300 "$program" "$@" && exit
failed "$program ended with the status $?"
