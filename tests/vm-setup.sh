#!/bin/sh
set -ex
cd /tmp/campus-fixture
chmod 600 tls.key
cp tls.crt /etc/ssl/certs/campus-fixture.pem
cat tls.crt >> /etc/ssl/certs/ca-certificates.crt
cp package-key.pem /etc/apk/keys/campus-gateway-lab.pem
apk verify gateway.apk luci.apk
apk add --no-network --force-reinstall ./gateway.apk ./luci.apk

# Free the factory LAN prefix for the isolated user switch; keep the test console link.
uci -q delete network.lan.ipaddr
uci add_list network.lan.ipaddr='192.168.1.1/24'
uci commit network
ifup lan
for space in campus a b headless maintlogin maintpeer switch; do
	ip netns add "$space"
	ip -n "$space" link set lo up
done
ip link add parent type veth peer name campus-lan netns campus
ip link set parent up
ip addr add 192.0.2.2/24 dev parent
ip route add default via 192.0.2.1 dev parent
ip -n campus link set campus-lan up
ip -n campus addr add 192.0.2.1/24 dev campus-lan
for target in 10 11 12; do ip -n campus addr add "198.51.100.$target/32" dev campus-lan; done
pool="192.0.2.50,192.0.2.90,255.255.255.0,2m"
[ ! -e capacity.mode ] || pool="192.0.2.50,192.0.2.220,255.255.255.0,10m"
ip netns exec campus dnsmasq --conf-file=/dev/null --interface=campus-lan --bind-interfaces --port=0 \
	--pid-file=/tmp/campus-upstream.pid --dhcp-leasefile=/tmp/campus-upstream.leases --dhcp-authoritative \
	--dhcp-range="$pool" \
	--dhcp-option=option:router,192.0.2.1 --dhcp-option=option:dns-server,192.0.2.1
ip netns exec campus /tmp/campus-fixture/mock-campus > /tmp/campus-mock.log 2>&1 &
ip netns exec campus tcpdump -l -eni campus-lan host 198.51.100.12 > /tmp/campus-packets.log 2>&1 &

ip -n switch link add sw type bridge
ip -n switch link set sw up
# Existing LAN router, at .1 with no DHCP service.
ip -n switch addr add 192.168.30.1/24 dev sw
if [ -f bridge.mode ]; then
	ip link add lan0 type bridge
	ip link add switch-link type veth peer name to-router netns switch
	ip link set switch-link master lan0
	ip link set switch-link up
else
	ip link add lan0 type veth peer name to-router netns switch
fi
ip -n switch link set to-router master sw
ip -n switch link set to-router up
ip link set lan0 up
ip addr add 192.168.30.2/24 dev lan0
i=1
for space in a b headless maintlogin maintpeer; do
	ip -n switch link add "port-$space" type veth peer name e0 netns "$space"
	ip -n switch link set "port-$space" master sw
	ip -n switch link set "port-$space" up
	ip -n "$space" link set dev e0 address "02:00:00:00:20:0$i"
	ip -n "$space" link set e0 up
	i=$((i + 1))
done
ip -n maintlogin addr add 192.168.30.10/24 dev e0
ip -n maintpeer addr add 192.168.30.11/24 dev e0
for space in maintlogin maintpeer; do ip -n "$space" route add default via 192.168.30.2; done
ip netns exec maintlogin ping -c 1 -W 2 192.168.30.1
sysctl -w net.ipv4.ip_forward=1
ping -c 1 -W 1 192.0.2.1
printf '192.168.30.2 gateway.test\n' >> /etc/hosts
uci add_list dhcp.@dnsmasq[0].notinterface=lan0
uci commit dhcp
/etc/init.d/dnsmasq restart

cat >/tmp/campus-user-hook <<'SCRIPT'
#!/bin/sh
case "$1" in
	bound|renew)
		ip address replace "$ip/24" dev "$interface"
		ip route replace default via 192.168.30.2 dev "$interface"
		;;
esac
SCRIPT
chmod 755 /tmp/campus-user-hook

ip netns exec a ip route show
dnsmasq --conf-file=/dev/null --interface=lan0 --bind-interfaces --port=0 \
	--pid-file=/tmp/campus-users.pid --dhcp-authoritative --dhcp-leasefile=/tmp/cg-users.leases \
	--dhcp-range=192.168.30.50,192.168.30.90,255.255.255.0,1h \
	--dhcp-option=option:router,192.168.30.2 --dhcp-option=option:dns-server,192.168.30.2 \
	--dhcp-option-force=114,https://gateway.test:8443/capport \
	--dhcp-host=02:00:00:00:20:01,192.168.30.51 --dhcp-host=02:00:00:00:20:02,192.168.30.52 \
	--dhcp-host=02:00:00:00:20:03,192.168.30.53

uci batch <<'UCI'
set firewall.fixture_campus=zone
set firewall.fixture_campus.name='fixture_campus'
set firewall.fixture_campus.device='parent'
set firewall.fixture_campus.input='REJECT'
set firewall.fixture_campus.output='ACCEPT'
set firewall.fixture_campus.forward='REJECT'
set firewall.fixture_campus.masq='1'
commit firewall
UCI
/etc/init.d/firewall reload
umask 077
printf 'mock-luci-password\nmock-luci-password\n' | passwd root
uci set rpcd.reader=login
uci set rpcd.reader.username=reader
uci set rpcd.reader.password='$p$root'
uci add_list rpcd.reader.read=luci-app-campus-gateway
uci commit rpcd
/etc/init.d/rpcd restart
uci set uhttpd.main.cert=/tmp/campus-fixture/tls.crt
uci set uhttpd.main.key=/tmp/campus-fixture/tls.key
uci commit uhttpd
/etc/init.d/uhttpd start
printf '%s\n' mock-campus-fas-key-not-used-on-real-sites > fas.key
cat > /etc/campus-gateway/config.json <<'JSON'
{
  "enabled": true,
  "mode": "trusted-lab-only",
  "uplink": "parent",
  "users_bridge": "lan0",
  "users": "192.168.30.2/24",
  "portal_host": "gateway.test",
  "tls_cert": "/tmp/campus-fixture/tls.crt",
  "tls_key": "/tmp/campus-fixture/tls.key",
  "fas_key_file": "/tmp/campus-fixture/fas.key",
  "provider": "mock",
  "portal_url": "https://login.campus.test/auth",
  "portal_targets": [{"host":"login.campus.test","ip":"198.51.100.10","port":443}],
  "probe_url": "https://probe.campus.test/status",
  "probe_ip": "198.51.100.11",
  "probe_ca": "/tmp/campus-fixture/tls.crt",
  "lease_file": "/tmp/cg-users.leases",
  "opennds": true
}
JSON
chmod 644 /etc/campus-gateway/config.json
ln -sf /tmp/cg-users.leases /tmp/dhcp.leases
campus-gatewayd site
campus-gatewayd site --apply
/etc/init.d/campus-gateway start
for space in a b headless; do
	ip netns exec "$space" udhcpc -x "hostname:fixture-$space" -i e0 -q -n -t 4 -T 1 -s /tmp/campus-user-hook
done
for n in $(seq 1 30); do
	[ -S /var/run/campus-gateway/portal.sock ] && break
	sleep 1
done
test -S /var/run/campus-gateway/portal.sock || { logread -e campus-gateway; exit 1; }
campus-gatewayd doctor
