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
cp "$file" "$file.old" &&
	cat "$RENEWED_LINEAGE/fullchain.pem" "$RENEWED_LINEAGE/privkey.pem" >"$file.new" &&
	mv "$file.new" "$file" || exit 1
if ! /usr/sbin/nginx -t -q -c /etc/simple-panel/nginx/nginx.conf; then
	mv "$file.old" "$file"
	exit 1
fi
rm -f "$file.old"
systemctl reload nginx.service
