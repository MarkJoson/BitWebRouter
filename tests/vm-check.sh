#!/bin/sh
set -ex
cd /tmp/campus-fixture
CA=/tmp/campus-fixture/tls.crt
PORTAL=https://gateway.test:8443
MARKED_URL=https://internet.campus.test/
internet() {
	ip netns exec "$1" curl --noproxy '*' -fsS --max-time 3 --cacert "$CA" \
		--resolve internet.campus.test:443:198.51.100.12 "$MARKED_URL"
}
wait_internet() {
	for tries in $(seq 1 12); do
		if result=$(internet "$1" 2>/dev/null); then
			printf '%s\n' "$result"
			return 0
		fi
		sleep 1
	done
	internet "$1"
}
portal() {
	space=$1; shift
	curl_ns "$space" --resolve gateway.test:8443:192.168.30.2 "$@"
}
curl_ns() {
	zone=$1; shift
	ip netns exec "$zone" curl --noproxy '*' -fsS --max-time 15 --cacert "$CA" "$@"
}
start() {
	portal "$1" -c "/tmp/cg-$1.cookie" -H "Origin: $PORTAL" -H 'Content-Type: application/json' \
		-d '{"auto":true}' "$PORTAL/api/v1/device/session" > "/tmp/cg-$1-session"
	token=$(jsonfilter -i "/tmp/cg-$1-session" -e '@.csrf')
	test -n "$token"
	printf '%s' "$token" > "/tmp/cg-$1-token"
}
status() {
	portal "$1" -b "/tmp/cg-$1.cookie" "$PORTAL/api/v1/device/status"
}
action() {
	space=$1; path=$2; data=$3; method=${4:-POST}
	set --
	# A simultaneous scheduled probe can rate-limit an explicit status check.
	if [ "$path" = auth-attempts/check ]; then set -- --retry 3 --retry-delay 2; fi
	portal "$space" "$@" -b "/tmp/cg-$space.cookie" -X "$method" -H "Origin: $PORTAL" \
		-H 'Content-Type: application/json' -H "X-CSRF-Token: $(cat "/tmp/cg-$space-token")" \
		-d "$data" "$PORTAL/api/v1/$path"
}
wait_state() {
	for trial in $(seq 1 45); do
		snapshot=$(status "$1" || true)
		state=$(printf '%s' "$snapshot" | jsonfilter -e '@.data.status' 2>/dev/null || true)
		if [ "$state" = "$2" ]; then printf '%s\n' "$snapshot"; return 0; fi
		sleep 1
	done
	logread -e campus-gateway || true
	logread -e opennds || true
	ndsctl json || true
	ip -4 rule
	nft list table inet campus_gateway
	cat /tmp/campus-mock.log
	return 1
}
login() {
	curl_ns "$1" --resolve login.campus.test:443:198.51.100.10 \
		--data 'password=mock-fixture-secret' https://login.campus.test/auth
}
for n in $(seq 1 35); do
	if ndsctl status >/tmp/cg-nds; then break; fi
	sleep 1
done
ndsctl status
if internet headless; then exit 1; fi
ip netns exec a ping -c 1 -W 1 192.168.30.52

portal a "$PORTAL/portal" >/tmp/cg-page
grep -q 'id="exit-ip"' /tmp/cg-page

# No portal session or connect request: a DHCP-only device can reach the school.
for n in $(seq 1 45); do
    if curl_ns headless --max-time 3 --resolve login.campus.test:443:198.51.100.10 https://login.campus.test/auth | grep -Fq 'Mock campus'; then break; fi
    sleep 1
done
curl_ns headless --resolve login.campus.test:443:198.51.100.10 https://login.campus.test/auth | grep -F 'Mock campus'
if internet headless; then exit 1; fi

# Native LuCI and rpcd on the router HTTPS listener.
LUCI=https://gateway.test
luci() {
	curl_ns a --resolve gateway.test:443:192.168.30.2 "$@"
}
rpc() {
	luci -H 'Content-Type: application/json' -d "$1" "$LUCI/ubus"
}
login_rpc() {
	rpc "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"call\",\"params\":[\"00000000000000000000000000000000\",\"session\",\"login\",{\"username\":\"$1\",\"password\":\"mock-luci-password\"}]}" | jsonfilter -e '@.result[1].ubus_rpc_session'
}
gateway_rpc() {
	rpc "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"call\",\"params\":[\"$1\",\"campus-gateway\",\"$2\",$3]}"
}
denied() {
	response=$(gateway_rpc "$@")
	test "$(printf '%s' "$response" | jsonfilter -e '@.error.code')" = -32002 ||
		test "$(printf '%s' "$response" | jsonfilter -e '@.result[0]')" = 6
}
luci "$LUCI/luci-static/resources/view/campus-gateway/status.js" | grep 'claim_accept'
luci -L -c /tmp/luci.cookie -b /tmp/luci.cookie -d 'luci_username=root&luci_password=mock-luci-password' \
	"$LUCI/cgi-bin/luci/admin/services/campus-gateway" >/tmp/cg-luci.html
grep -q 'campus-gateway/status' /tmp/cg-luci.html
anonymous=00000000000000000000000000000000
denied "$anonymous" status '{}'
reader=$(login_rpc reader)
operator=$(login_rpc root)
test -n "$reader" && test -n "$operator"
test "$(gateway_rpc "$reader" status '{}' | jsonfilter -e '@.result[1].data.health.policy_ready')" = true
denied "$reader" disconnect '{"mac":"02:00:00:00:20:01"}'
test "$(gateway_rpc "$operator" status '{}' | jsonfilter -e '@.result[1].data.health.policy_ready')" = true
ls -ln /var/run/campus-gateway/admin.sock | grep -Eq '^srw-------[[:space:]]+[0-9]+[[:space:]]+0[[:space:]]+0[[:space:]]'
if portal a "$PORTAL/admin"; then exit 1; fi
if ip netns exec a curl --connect-timeout 2 -ksf https://192.168.30.2:9443/admin; then exit 1; fi

# A captured HTTP request reaches a trusted HTTPS FAS with a real client identifier.
ip netns exec a curl -sS --max-time 5 --resolve cpd.fixture.test:80:198.51.100.12 \
	-D /tmp/cg-cpd -o /dev/null http://cpd.fixture.test/
grep -i '^Location: https://gateway.test:8443/portal?' /tmp/cg-cpd
fas=$(sed -n 's/^[Ll]ocation: .*?[Ff][Aa][Ss]=\([^&[:space:]]*\).*/\1/p' /tmp/cg-cpd)
test -n "$fas"
portal a -c /tmp/cg-a.cookie -H "Origin: $PORTAL" -H 'Content-Type: application/json' \
	-d "{\"auto\":true,\"fas\":\"$fas\"}" "$PORTAL/api/v1/device/session" >/tmp/cg-a-session
jsonfilter -i /tmp/cg-a-session -e '@.csrf' | tr -d '\n' >/tmp/cg-a-token
start b
wait_state a AUTH_REQUIRED
wait_state b AUTH_REQUIRED
if internet a; then exit 1; fi

login a
a_attempt=$(status a | jsonfilter -e '@.data.attempt')
sleep 5
action a auth-attempts/check "{\"value\":\"$a_attempt\"}"
wait_state a ACTIVE
if internet b; then exit 1; fi
login b
b_attempt=$(status b | jsonfilter -e '@.data.attempt')
action b auth-attempts/check "{\"value\":\"$b_attempt\"}"
wait_state b ACTIVE
a_wan=$(wait_internet a)
b_wan=$(wait_internet b)
test "$a_wan" != "$b_wan"
test "$a_wan" != 192.0.2.2
test "$b_wan" != 192.0.2.2
ip netns exec a nslookup active.campus.test 192.168.30.2 | grep 198.51.100.12
grep -F "\"ip\":\"$a_wan\",\"service\":\"dns\"" /tmp/campus-mock.log
grep -m1 -F "$a_wan" /tmp/campus-packets.log
grep -m1 -F "$b_wan" /tmp/campus-packets.log
wan_if() {
    ip -o -4 addr show | awk -v ip="$1" '$2 ~ /^cwan/ && index($4,ip "/")==1 { split($2,dev,"@"); print dev[1] }'
}
a_if=$(wan_if "$a_wan")
b_if=$(wan_if "$b_wan")
test -n "$a_if" && test -n "$b_if"
ip -j link show "$a_if" | jsonfilter -e '@[0].address' >/tmp/cg-wan1-mac
ip -j link show "$b_if" | jsonfilter -e '@[0].address' >/tmp/cg-wan2-mac
test "$(cat /tmp/cg-wan1-mac)" != "$(cat /tmp/cg-wan2-mac)"
grep -m1 "$(cat /tmp/cg-wan1-mac).* $a_wan\." /tmp/campus-packets.log
grep -m1 "$(cat /tmp/cg-wan2-mac).* $b_wan\." /tmp/campus-packets.log
test "$(portal a "$PORTAL/capport" | jsonfilter -e '@.captive')" = false

status a | jsonfilter -e '@.data.devices[0].hostname' | grep -qx fixture-a
action a device/retention '{}'
test "$(status a | jsonfilter -e '@.data.retained')" = true
test "$(status a | jsonfilter -e '@.data.retain_until')" -gt "$(date +%s)"
action a device/retention '{}' DELETE
start headless
original_mac=$(status headless | jsonfilter -e '@.data.exit_mac')
action headless device/rotate "{\"value\":\"$original_mac\"}"
wait_state headless AUTH_REQUIRED
next_mac=$(status headless | jsonfilter -e '@.data.exit_mac')
test -n "$next_mac" && test "$next_mac" != "$original_mac"
test "$(wait_internet a)" = "$a_wan"
test "$(wait_internet b)" = "$b_wan"

# Two statically addressed maintenance devices share a separate, automatically allocated WAN.
denied "$reader" maintenance_set '{"ip":"192.168.30.10","mac":"","login":true}'
maint_set() {
    gateway_rpc "$operator" maintenance_set "$1" | jsonfilter -e '@.result[1].data.status' | grep -qx OK
}
maint_status() {
    gateway_rpc "$operator" status '{}' | jsonfilter -e '@.result[1].maintenance_status'
}
maint_set '{"ip":"192.168.30.10","mac":"","login":true}'
maint_set '{"ip":"192.168.30.11","mac":"02:00:00:00:20:05","login":false}'
for n in $(seq 1 40); do [ "$(maint_status)" = AUTH_REQUIRED ] && break; sleep 1; done
test "$(maint_status)" = AUTH_REQUIRED
if login maintpeer; then exit 1; fi
login maintlogin
for n in $(seq 1 45); do [ "$(maint_status)" = ACTIVE ] && break; sleep 1; done
test "$(maint_status)" = ACTIVE
maintenance_wan=$(wait_internet maintlogin)
test -n "$maintenance_wan" && test "$maintenance_wan" != "$a_wan" && test "$maintenance_wan" != "$b_wan"
test "$(wait_internet maintpeer)" = "$maintenance_wan"
if grep -q '192.168.30.2[01] ' /tmp/cg-users.leases; then exit 1; fi
ip -n maintpeer addr del 192.168.30.11/24 dev e0
ip -n maintpeer addr add 192.168.30.21/24 dev e0
ip -n maintpeer route replace default via 192.168.30.2
ip netns exec maintpeer arping -U -c 2 -I e0 192.168.30.21 || true
test "$(wait_internet maintpeer)" = "$maintenance_wan"
ip -n maintpeer link set dev e0 address 02:00:00:00:20:15
sleep 18
if internet maintpeer; then exit 1; fi
ip -n maintpeer link set dev e0 address 02:00:00:00:20:05
sleep 16
test "$(wait_internet maintpeer)" = "$maintenance_wan"
gateway_rpc "$operator" maintenance_remove '{"mac":"02:00:00:00:20:05"}' | jsonfilter -e '@.result[1].data.status' | grep -qx OK
if internet maintpeer; then exit 1; fi
gateway_rpc "$operator" maintenance_remove '{"mac":"02:00:00:00:20:04"}' | jsonfilter -e '@.result[1].data.status' | grep -qx OK

# Two independently authenticated WANs import different providers.
panel() {
	space=$1; shift
	portal "$space" -b "/tmp/cg-$space.cookie" "$@"
}
for space in a b; do
	action "$space" device/proxy/enable '{}'
	for n in $(seq 1 30); do panel "$space" "$PORTAL/clash/version" && break; sleep 1; done
	action "$space" device/proxy/remote "{\"value\":\"https://internet.campus.test/subscription/node-$space\"}"
	for n in $(seq 1 35); do
		panel "$space" "$PORTAL/clash/proxies" >/tmp/cg-proxies-$space && grep -q "node-$space" /tmp/cg-proxies-$space && break
		sleep 1
	done
	grep -q "node-$space" /tmp/cg-proxies-$space
done
grep -F '"event":"node-a","ip":"'"$a_wan"'","service":"subscription"' /tmp/campus-mock.log
grep -F '"event":"node-b","ip":"'"$b_wan"'","service":"subscription"' /tmp/campus-mock.log
if grep -q 'node-b' /tmp/cg-proxies-a; then exit 1; fi
test "$(wait_internet a)" = 192.0.2.1
test "$(wait_internet b)" = 192.0.2.1
# The proxy API and DNS listener can become ready in separate reconciliation cycles.
for n in $(seq 1 12); do
    ip netns exec a nslookup example.campus.test 192.168.30.2 > /tmp/cg-proxy-dns 2>&1 || true
    grep -q '198.51.100.12' /tmp/cg-proxy-dns && break
    sleep 1
done
grep -F '198.51.100.12' /tmp/cg-proxy-dns
action a device/claims '{"value":"192.168.30.53"}'
test "$(wait_internet headless)" = 192.0.2.1
start headless
if panel headless "$PORTAL/clash/connections"; then exit 1; fi
if action headless device/proxy/disable '{}'; then exit 1; fi
panel a "$PORTAL/dashboard/" | grep -q MetaCubeXD
if panel a -X PATCH -H "Origin: $PORTAL" -d '{}' "$PORTAL/clash/configs"; then exit 1; fi
# Import and switch a local selector while A continues to use its subscription.
action b device/proxy/import '{"value":"proxy-groups: [{name: lab-selector, type: select, proxies: [DIRECT, REJECT]}]\nrules: [\"MATCH,lab-selector\"]"}'
for n in $(seq 1 25); do
	panel b "$PORTAL/clash/proxies/lab-selector" 2>/dev/null | grep -q DIRECT && break
	sleep 1
done
test "$(wait_internet b)" = "$b_wan"
test "$(echo who | ip netns exec b socat -T3 -t2 STDIO UDP:198.51.100.12:5454)" = "$b_wan"
panel b -X PUT -H "Origin: $PORTAL" -H 'Content-Type: application/json' -d '{"name":"REJECT"}' "$PORTAL/clash/proxies/lab-selector"
if panel b -X PUT -H "Origin: $PORTAL" -H 'Content-Type: application/json' -d '{"name":"removed"}' "$PORTAL/clash/proxies/lab-selector"; then exit 1; fi
if internet b; then exit 1; fi
test "$(internet a)" = 192.0.2.1
generation=$(cut -d: -f2 "/sys/class/net/$a_if/ifalias")
for path in /proc/[0-9]*/root; do
	case "$(readlink "$path" || true)" in
		*/proxy-"$generation"/root) ownerpid=${path%/root}; ownerpid=${ownerpid#/proc/}; break ;;
	esac
done
test -n "$ownerpid"
grep -E '^(VmRSS|Uid|CapEff):' "/proc/$ownerpid/status"
kill -KILL "$ownerpid"
if internet a; then exit 1; fi
if internet headless; then exit 1; fi
test "$(wait_internet a)" = 192.0.2.1 || {
	for n in $(seq 1 40); do [ "$(internet a 2>/dev/null)" = 192.0.2.1 ] && break; sleep 1; done
	test "$(internet a)" = 192.0.2.1
}
# An established dashboard stream must lose access when its WAN is released.
panel b -sS --http1.1 --max-time 30 -H "Origin: $PORTAL" -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
	-H 'Sec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==' -H 'Sec-WebSocket-Version: 13' \
	-D /tmp/cg-ws-headers -o /tmp/cg-ws-body "$PORTAL/clash/connections" &
stream=$!
for n in $(seq 1 6); do grep -q '101 Switching Protocols' /tmp/cg-ws-headers 2>/dev/null && break; sleep 1; done
grep -q '101 Switching Protocols' /tmp/cg-ws-headers
action b device/disconnect '{}'
for n in $(seq 1 8); do kill -0 "$stream" 2>/dev/null || break; sleep 1; done
if kill -0 "$stream" 2>/dev/null; then exit 1; fi
test ! -e "/sys/class/net/cgt${b_if#cwan}"
if panel b "$PORTAL/clash/connections"; then exit 1; fi
action a device/members '{"value":"02:00:00:00:20:03"}' DELETE
action headless device/connect '{}'
test "$(status headless | jsonfilter -e '@.data.proxy')" = off
if panel headless "$PORTAL/clash/connections"; then exit 1; fi
action headless device/disconnect '{}'
action a device/claims '{"value":"192.168.30.53"}'
action b device/connect '{}'
wait_state b ACTIVE
for n in $(seq 1 30); do
	[ "$(status b | jsonfilter -e '@.data.proxy')" = running ] && break
	sleep 1
done
test "$(panel b "$PORTAL/clash/proxies/lab-selector" | jsonfilter -e '@.now')" = REJECT
if internet b; then exit 1; fi
action b device/proxy/disable '{}'
test "$(wait_internet a)" = 192.0.2.1
test "$(wait_internet b)" = "$b_wan"

# Invalidate A's mock upstream session while B remains authenticated.
curl_ns a --resolve login.campus.test:443:198.51.100.10 -X DELETE https://login.campus.test/auth
sleep 5
action a auth-attempts/check "{\"value\":\"$a_attempt\"}"
wait_state a AUTH_REQUIRED
# The owner and an already-bound member can both reach the official portal before either logs in.
for member in a headless; do
	curl_ns "$member" --resolve login.campus.test:443:198.51.100.10 https://login.campus.test/auth | grep -F 'Mock campus'
	if internet "$member"; then exit 1; fi
done
test "$(internet b)" = "$b_wan"
# Reclaim the unauthenticated WAN. Only the member returns to log in.
action a device/disconnect '{}'
ip -n switch link set port-a down
start headless
action headless device/connect '{}'
wait_state headless AUTH_REQUIRED
member_attempt=$(status headless | jsonfilter -e '@.data.attempt')
test -n "$member_attempt" && test "$member_attempt" != "$a_attempt"
login headless
sleep 5
action headless auth-attempts/check "{\"value\":\"$member_attempt\"}"
wait_state headless ACTIVE
test "$(wait_internet headless)" = 192.0.2.1
if panel headless "$PORTAL/clash/connections"; then exit 1; fi
ip -n switch link set port-a up
test "$(wait_internet a)" = 192.0.2.1
start a
test "$(status a | jsonfilter -e '@.data.proxy')" = running

action a device/proxy/disable '{}'
test "$(wait_internet a)" = "$a_wan"
# No-browser claim directly, active independent device requires opt-in.
action a device/claims '{"value":"192.168.30.53"}'
sleep 3
test "$(wait_internet headless)" = "$a_wan"
action a device/claims '{"value":"02:00:00:00:20:02"}'
request=$(status b | jsonfilter -e '@.data.incoming[0].id')
test -n "$request"
test "$(internet b)" = "$b_wan"
action b device/claims/accept "{\"value\":\"$request\"}"
sleep 3
test "$(wait_internet b)" = "$a_wan"

# Move the same MAC to a new lease and verify its original WAN.
ip -n headless addr del 192.168.30.53/24 dev e0
ip -n headless addr add 192.168.30.63/24 dev e0
ip -n headless route replace default via 192.168.30.2
sed -i 's/192\.168\.30\.53/192.168.30.63/' /tmp/cg-users.leases
test "$(wait_internet headless)" = "$a_wan"
status a | jsonfilter -e '@.data.devices[@.mac="02:00:00:00:20:03"].ip' | grep -qx 192.168.30.63

# A different MAC cannot inherit the original IP's forwarding permission.
ip -n headless link set e0 address 02:00:00:00:20:13
sleep 17
if internet headless; then exit 1; fi
ip -n headless link set e0 address 02:00:00:00:20:03
sleep 16
test "$(wait_internet headless)" = "$a_wan"

# Disconnect just one terminal behind the switch. The gateway LAN stays up.
ip -n switch link set port-a down
sleep 20
test "$(cat /sys/class/net/lan0/carrier)" = 1
if nft list set inet campus_gateway observed | grep -q '192.168.30.51'; then exit 1; fi
test "$(internet headless)" = "$a_wan"
ip -n switch link set port-a up
test "$(wait_internet a)" = "$a_wan"

# Freeze reconciliation and verify that kernel leases expire on their own.
controller=$(cat /var/run/campus-gateway/controller.pid)
kill -STOP "$controller"
trap 'kill -CONT "$controller" 2>/dev/null || true' EXIT
sleep 16
if internet a; then exit 1; fi
kill -CONT "$controller"
trap - EXIT
for n in $(seq 1 15); do
	if [ "$(internet a 2>/dev/null)" = "$a_wan" ]; then break; fi
	sleep 1
done
test "$(internet a)" = "$a_wan"

# Reload fw4 before the daemon can renew the new table.
kill -STOP "$controller"
trap 'kill -CONT "$controller" 2>/dev/null || true' EXIT
/etc/init.d/firewall reload
if internet a; then exit 1; fi
kill -CONT "$controller"
trap - EXIT
test "$(wait_internet a)" = "$a_wan"

# Restart openNDS independently and check that the WAN and controller survive.
old_nds=$(pidof opennds)
test "/proc/$old_nds/root/etc/init.d/opennds" -ef /usr/libexec/campus-gateway/restart-nds
if test /etc/init.d/opennds -ef /usr/libexec/campus-gateway/restart-nds; then exit 1; fi
kill -TERM "$old_nds"
for n in $(seq 1 44); do
	new_nds=$(pidof opennds || true)
	if [ -n "$new_nds" ] && [ "$new_nds" != "$old_nds" ] && [ "$(internet a 2>/dev/null)" = "$a_wan" ]; then break; fi
	sleep 1
done
test "$(cat /var/run/campus-gateway/controller.pid)" = "$controller"
test "$(pidof opennds)" != "$old_nds"
test "$(internet a)" = "$a_wan"

# A missing group routing table never falls back to the fixed WAN.
a_if=$(wan_if "$a_wan")
test -n "$a_if"
slot=$(echo "${a_if#cwan}" | sed 's/^0*//')
ip -4 route flush table "$((12000 + slot))"
if internet a; then exit 1; fi
/etc/init.d/firewall reload
if internet a; then exit 1; fi

test "$(gateway_rpc "$operator" disconnect '{"mac":"02:00:00:00:20:01"}' | jsonfilter -e '@.result[1].data.status')" = OK
test -f /etc/campus-gateway/state/gateway.sqlite
if grep -q 'mock-fixture-secret' /etc/campus-gateway/state/gateway.sqlite*; then exit 1; fi
/etc/init.d/campus-gateway stop
test "$(ubus call campus-gateway status | jsonfilter -e '@.error')" = SERVICE_UNAVAILABLE
if internet a; then exit 1; fi
for n in $(seq 1 25); do
	test -z "$(ip -o link show | grep cwan || true)" && break
	sleep 1
done
test -z "$(ip -o link show | grep cwan || true)"
campus-gatewayd site --rollback
if nft list table inet campus_gateway; then exit 1; fi
apk del luci-app-campus-gateway campus-gateway
test ! -e /usr/sbin/campus-gatewayd
