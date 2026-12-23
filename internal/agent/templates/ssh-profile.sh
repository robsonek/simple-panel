# shellcheck shell=sh
# Managed by simple-panel; changes are overwritten.
# /etc/profile has just set PATH anew. In a session of a site, php is the version
# of that site.
case ${USER-} in
sp_*) PATH=/etc/simple-panel/bin/$USER:$PATH ;;
esac
