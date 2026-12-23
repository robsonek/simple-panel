#!/bin/sh
# Managed by simple-panel; changes are overwritten.
# The units of cron jobs start this as the user of the site: cron-run ID
if [ -x /usr/bin/simple-panel ]; then
	exec /usr/bin/simple-panel cron-run "$1"
fi
# The panel was removed. Its sites go on, and so must their jobs. No result is
# recorded.
user=$(id -un) || exit 1
command=$(cat "/etc/simple-panel/cron/$user/$1.command") || exit 1
cd "$HOME" || exit 1
exec /usr/bin/env -i HOME="$HOME" USER="$user" LANG=C.UTF-8 \
	PATH="/etc/simple-panel/bin/$user:/usr/local/bin:/usr/bin:/bin" \
	/bin/bash -c -- "$command" >/dev/null 2>&1
