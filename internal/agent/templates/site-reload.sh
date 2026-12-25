#!/bin/sh
# Managed by simple-panel; changes are overwritten.
#
# For the end of a deployment: has the PHP of this site read the new files, and lets the requests
# end that are under way. Exits with 1 and says why if that is not possible.
if [ -x /usr/bin/simple-panel ]; then
	exec /usr/bin/simple-panel site-reload "$@"
fi
echo "site-reload: simple-panel was removed from this server, so somebody with root has to run: systemctl reload sp-fpm-$(id -un).service" >&2
exit 1
