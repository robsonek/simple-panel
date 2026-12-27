#!/bin/bash
# Goes through everything with passkeys in a real browser: TestPasskeysInARealBrowser in internal/web.
# The test talks to a Chrome or Chromium that is started here with an empty profile and without a
# window, over two pipes. BROWSER is its path, unless it is in one of the usual places.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
browser=${BROWSER:-}
for known in '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' /usr/bin/google-chrome /usr/bin/chromium; do
	[ -n "$browser" ] || [ ! -x "$known" ] || browser=$known
done
[ -n "$browser" ] || { echo "browser-test: there is no Chrome or Chromium. Name one with BROWSER=PATH" >&2; exit 1; }

dir=$(mktemp -d)
pid=
cleanup() {
	if [ -n "$pid" ]; then
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	fi
	rm -rf "$dir"
}
trap cleanup EXIT
mkfifo "$dir/to" "$dir/from"

# The names of the panel lead to the test, which listens at this port.
port=${PORT:-18443}
# Opened for both directions, neither end waits for the other one.
"$browser" --headless=new --remote-debugging-pipe --user-data-dir="$dir/profile" --no-first-run --no-default-browser-check \
	--disable-background-networking --ignore-certificate-errors --host-resolver-rules="MAP *.example.com:8443 127.0.0.1:$port" \
	about:blank 3<>"$dir/to" 4<>"$dir/from" >"$dir/log" 2>&1 &
pid=$!

cd "$root"
SP_BROWSER=$dir SP_BROWSER_PORT=$port go test -count=1 -v -run 'InARealBrowser$' ./internal/web || {
	echo "What the browser has said:" >&2
	tail -n 20 "$dir/log" >&2
	exit 1
}
