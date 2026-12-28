#!/bin/sh
# Managed by simple-panel; changes are overwritten.
# The units of cron jobs start this as the user of the site: run ID, and run ID SLOT for a job that
# may overlap
#
# It is the first process of a namespace, to which every process of the job comes whose
# parent has ended. The shell stays, because it clears those away when they end, and
# because the kernel would not deliver the signal of "systemctl stop" to a first process
# that has not asked for it.
if [ -x /usr/bin/simple-panel ]; then
	/usr/bin/simple-panel cron-run "$@"
	exit
fi
# The panel was removed. Its sites go on, and so must their jobs. No result is
# recorded.
user=$(id -un) || exit 1
command=$(cat "/etc/simple-panel/cron/$user/$1.command") || exit 1
cd "$HOME" || exit 1
/usr/bin/env -i HOME="$HOME" USER="$user" LANG=C.UTF-8 \
	PATH="/etc/simple-panel/bin/$user:/usr/local/bin:/usr/bin:/bin" \
	PHP_INI_SCAN_DIR=":/etc/simple-panel/bin/$user" \
	/bin/bash -c -- "$command" >/dev/null 2>&1
