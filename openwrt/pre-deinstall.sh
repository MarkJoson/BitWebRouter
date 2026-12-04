#!/bin/sh
[ -z "$IPKG_INSTROOT" ] || exit 0
/etc/init.d/campus-gateway stop
if [ -f /etc/campus-gateway/state/previous-opennds ]; then
	/usr/sbin/campus-gatewayd site --rollback || exit 1
fi
