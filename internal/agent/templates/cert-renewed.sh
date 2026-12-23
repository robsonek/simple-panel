#!/bin/sh
# Managed by simple-panel; changes are overwritten.
# certbot runs this after each renewal, with the certificate in RENEWED_LINEAGE.
if [ -x /usr/bin/simple-panel ]; then
	exec /usr/bin/simple-panel hook cert-renewed
fi
# The panel was removed. Its sites go on, and so must their certificates.
file=/etc/simple-panel/tls/${RENEWED_LINEAGE##*/sp-}/letsencrypt.pem
[ -f "$file" ] || exit 0
umask 077
cat "$RENEWED_LINEAGE/fullchain.pem" "$RENEWED_LINEAGE/privkey.pem" >"$file.new" &&
	mv "$file.new" "$file" &&
	/usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf &&
	systemctl reload nginx.service
