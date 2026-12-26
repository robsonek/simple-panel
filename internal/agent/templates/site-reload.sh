#!/bin/sh
# Managed by simple-panel; changes are overwritten.
#
# For the end of a deployment: has the PHP and the programs of this site use the new files, and lets
# the requests and the jobs end that are under way. Exits with 1 and says why if that is not possible.
if [ -x /usr/bin/simple-panel ]; then
	exec /usr/bin/simple-panel site-reload "$@"
fi
echo "site-reload: simple-panel was removed from this server, so somebody with root has to run: systemctl reload sp-fpm-$(id -un).service; systemctl --job-mode=ignore-dependencies --no-block try-restart 'sp-program-$(id -un)-*.service'" >&2
exit 1
