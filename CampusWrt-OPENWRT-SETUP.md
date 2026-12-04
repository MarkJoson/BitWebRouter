# CampusWrt：OpenWrt x86-64 固件构建与配置实施指令

版本：v1.0 · 2026-12-04

适用对象：Codex / 工程实施代理。配套文件：`CampusGateway-SPEC.md`（产品行为、状态机、验收规范）。本文专门定义 OpenWrt 基础系统、软件包、网络配置、性能基线、部署和运维；不替代产品规范。冲突时以“不串线、默认拒绝、普通用户不向本系统提交校园网密码”为最高约束。

## 0. 执行任务与不可擅自变更的约束

已知环境：x86-64 软路由，16 个可用 CPU 核/线程（实际拓扑须探测），8 GB RAM；校园网有线上联，允许合法 MAC/IP 独立认证和正常 NAT；外置 TP-LINK TL-AP1208GC 暂时保留原厂 FIT 模式及现有 AC，不刷 AP、不重置、不改变现有无线配置。实际网卡芯片、磁盘、UEFI、AC 位置和转发模式未知。

交付目标：生成可复现的官方 OpenWrt 基础固件、独立 Campus Gateway 软件包、站点配置模板及安全应用脚本，支持在既有 OpenWrt 上安装，也支持新机器完整镜像。以 Developer 作为当前构建 Profile，附 Core、Pro 两个可选 Profile；安装不等于启用服务。

执行顺序：先盘点现有仓库与只读探测 → 锁定版本和包清单 → 在虚拟环境构建并验证 → 输出目标硬件配置及差异 → 在有现场控制台/备用管理路径的前提下应用 → 运行验收。没有目标设备访问权限时，只交付构建产物、脚本和本地测试报告，不声称已部署。任何未知端口、Portal URL、AC 地址、凭证 均不得猜测。禁止一键清空 UCI、`nft flush ruleset`、盲目更改当前 WAN MAC、默认覆盖已有 AC/DHCP 配置、未经授权写盘或重启真实设备。

## 1. 系统与固件构建

### 1.1 基线

| 项目 | 指定值 |
|---|---|
| upstream | 官方 OpenWrt 25.12.6（截至本文日期官方 x86/64 目录可核实） |
| target / profile | `x86/64` / `generic`（以 `make info` 确认） |
| 镜像 | ext4 combined-efi（UEFI）；另保留 legacy combined 镜像供需要时使用 |
| rootfs | 初始 2048 MiB；SSD 空间不足时停下并报告 |
| package manager | apk；禁止混用旧 opkg、其他版本或不匹配内核 ABI 的 kmod |
| firewall | firewall4 + nftables |
| 开发 | 同版本 SDK 构建 APK；ImageBuilder 打包；仅有确切缺失内核能力时使用 Buildroot |
| 系统名称 | CampusWrt（不修改 OpenWrt 上游身份与升级兼容元数据） |
| 文件 | `/etc/config/campus-gateway`、`/etc/campus-gateway/`、`/etc/init.d/campus-gateway` |
| 状态 | 运行时 `/run/campus-gateway`（先确认 `/run` 是否存在并为 tmpfs，否则 `/tmp/campus-gateway`）；持久 SQLite `/etc/campus-gateway/state.db`，可通过配置迁移到独立数据盘 |

不要以 Snapshot 或第三方整合固件替代官方基线。允许后续升级到已验证的同系列安全版本，但必须同步更新 SDK、ImageBuilder、kernel packages、包清单和测试结果。官方 feed 中应用包可能持续更新；记录实际 APK 版本、SHA256、仓库索引和签名，保留可重构的包缓存。不得仅凭版本字符串宣称逐字节可复现。

### 1.2 只读硬件/系统探测（在已有 OpenWrt 上执行）

```sh
ubus call system board
cat /etc/openwrt_release
uname -a
cat /proc/cpuinfo | grep -E '^(processor|model name|cpu cores|siblings)' | head -80
cat /proc/meminfo | head -12
cat /proc/partitions
mount
df -h
[ ! -d /sys/firmware/efi ] || echo 'UEFI boot'
ip -br link
ip -br addr
ip -4 route show table all
ip -4 rule show
bridge link
ip neigh show
ubus call network.interface dump
cat /etc/apk/repositories.d/distfeeds.list
apk list -I
# 可选工具存在后执行
command -v lspci >/dev/null && lspci -nnk
command -v lsblk >/dev/null && lsblk -o NAME,SIZE,TYPE,FSTYPE,MOUNTPOINTS
for p in /sys/class/net/*; do
    n=${p##*/}
    printf '\n%s\n' "$n"
    cat "$p/address" 2>/dev/null
    readlink -f "$p/device" 2>/dev/null || true
    if command -v ethtool >/dev/null; then
        ethtool -i "$n" 2>/dev/null || true
        ethtool -l "$n" 2>/dev/null || true
    fi
done
fw4 print
nft list ruleset
```

报告只读结果时脱敏账号、密钥、用户数据及真实校园网拓扑。端口映射必须通过物理插拔/链路状态、永久 MAC（如支持 `ethtool -P`）、PCI 位置和人工确认建立；不依赖 eth0 永远是 WAN。依据 PCI ID 选择网卡驱动（例如 Intel I225/I226 常见 igc、I210/i350 常见 igb、10G Intel 可能 ixgbe、Realtek 可能 r8169）；核实实际包名与硬件。不要为了所谓全驱动支持安装所有第三方 kmod。虚拟机需配置 virtio 网卡/存储及允许合法多源 MAC 的虚拟交换机。

### 1.3 构建主机命令

在 x86-64 Linux 构建机（普通用户，不在生产路由器上）执行。使用发行版所需的编译、归档工具（make、gcc/g++、git、curl、zstd、tar、Python 等）；实际依赖以构建工具自检为准。

```bash
set -euo pipefail
V=25.12.6
BASE="https://downloads.openwrt.org/releases/$V/targets/x86/64"
IB="openwrt-imagebuilder-$V-x86-64.Linux-x86_64.tar.zst"
SDK="openwrt-sdk-$V-x86-64_gcc-14.3.0_musl.Linux-x86_64.tar.zst"
mkdir -p build/upstream
cd build/upstream
for f in "$IB" "$SDK" sha256sums sha256sums.asc; do
    curl -fL --retry 3 -o "$f" "$BASE/$f"
done
# 先从独立可信渠道安装并验证官方发布签名公钥，不能盲目信任同站点下载的任意密钥。
gpg --verify sha256sums.asc sha256sums
awk -v a="$IB" -v b="$SDK" '$2==a || $2=="*"a || $2==b || $2=="*"b' sha256sums > tools.sha256
[ "$(wc -l < tools.sha256)" -eq 2 ]
sha256sum -c tools.sha256
tar --zstd -xf "$IB"
tar --zstd -xf "$SDK"
```

SDK 中挂载/链接项目包目录或 feed，按 SDK `feeds` 和 Go 包构建说明配置，先更新、安装所需 feed 再执行 `make package/campus-gateway/compile V=s`，生成目标 APK；LuCI 自定义包类似。使用项目自有签名密钥生成并签名 APK 仓库，并将公钥纳入固件/测试机信任库；私钥不入仓库。ImageBuilder 的 `packages/` 或自有已签名 feed 采用该版本实际支持的本地包机制。先验证 `make info`、`make help`、实际 `ROOTFS_PARTSIZE` 是否支持以及构建日志。包清单按下面章节生成，不直接复制未验证的名字：

```bash
# 在解压的 ImageBuilder 内；以下环境变量由仓库脚本提供
make info
make manifest PROFILE=generic PACKAGES="$RESOLVED_PACKAGES"
make image PROFILE=generic ROOTFS_PARTSIZE=2048 \
    PACKAGES="$RESOLVED_PACKAGES" FILES="$SITE_NEUTRAL_OVERLAY"
```

`SITE_NEUTRAL_OVERLAY` 只包含通用、不会改变未知现场网口和认证的初始文件；具体站点配置单独应用。检查实际镜像分区大小和类型，不能假定参数一定生效。输出 `.img.gz`、manifest、hash、版本锁文件、构建日志、软件包及来源说明；生成首次启动配置、升级/回滚说明。开发期用 QEMU qcow2 或物理备用磁盘验证镜像后，方可由管理员刷写指定硬盘。不得默认执行 `dd`，不得自动格式化或调整已有数据盘。升级使用经过验证的镜像并先备份，不做全系统 `apk upgrade`。

## 2. 软件包和 Profile

### 2.1 Core（强制能力）

以下为需要安装或确认已由基础镜像提供的包名候选。脚本应从锁定的官方仓库索引解析准确包名、版本、依赖和 kmod ABI，并将最终清单写入 `firmware/packages.lock`。必需功能缺失则构建失败；可选包缺失则单独报告。禁止静默用第三方 feed 填补。

```text
luci
luci-ssl
luci-theme-material
luci-i18n-base-zh-cn
luci-i18n-firewall-zh-cn
luci-i18n-package-manager-zh-cn
firewall4
nftables
ip-full
kmod-macvlan
conntrack
dnsmasq
curl
ca-bundle
ca-certificates
ubus
uci
procd
dropbear
opennds
campus-gateway
luci-app-campus-gateway
```

- 内核须支持 IPv4 forwarding、bridge、Macvlan、policy routing、conntrack、NAT 和 nftables map/set。相关 kmod 以实际依赖、内核内建能力和目标索引确定，不重复安装冲突包。
- DHCP 客户端使用 BusyBox `udhcpc`，确认 `udhcpc --help`，动态 WAN 使用独立 hook；LAN DHCP 使用 dnsmasq。若需要 DNSSEC/IPSet 等功能再评估替换为 `dnsmasq-full`，不能同时安装两种冲突变体。不能以全局 DNS 替代组级出口。
- Go 后端 SQLite 实现及依赖按 SDK 交叉编译条件选择；若纯 Go 驱动可满足需求则无需安装数据库服务器。`sqlite3` CLI 仅作为调试可选包。
- 核心服务、门户、LuCI 管理包尚未实现时，M0/M1 开发镜像可以不含自研包，但必须标明 bootstrap 镜像，不能称为完整产品。

### 2.2 Pro（Core + 日常网络管理）

| 包名候选 | 默认运行状态与范围 |
|---|---|
| `luci-app-statistics`、对应 collectd CPU/load/memory/interface/conntrack 插件 | 启用必要采集；保留最近短期历史；长期存储放外部服务器或专用盘 |
| `luci-app-nlbwmon`、`luci-app-vnstat2` | 可用性验证后启用；仅辅助设备/接口统计，不是用户组账本 |
| `lldpd`、`luci-app-lldpd` | 只在可信内部物理链路启用，禁止向校园网 WAN 宣告内部设备信息 |
| `prometheus-node-exporter-lua` 及按需 collector | 默认仅回环监听 |
| `wireguard-tools`、`luci-proto-wireguard` | 安装；默认不创建 VPN，按需配置 |
| `tailscale` | 安装可选；默认停止，不接管 DNS/默认路由/用户网 |
| `luci-app-wol`、`etherwake` | 安装，管理员授权使用 |
| `luci-app-sqm`、`kmod-sched-cake`、`kmod-ifb`、`tc-full` | 安装，默认停止；性能测试后按物理链路开启 |
| `adguardhome` 或 `luci-app-adblock-fast` | 可选，只启用其中一种；默认停止，不自动重写 dnsmasq 或认证 DNS |
| `luci-app-acme`、`luci-app-ddns`、`luci-app-frpc` | 按需求安装，默认停止；不自动开 WAN 入口 |
| `luci-app-ttyd` | 可选，默认停止；按需开启并要求管理员认证 |

### 2.3 Developer（当前推荐，Pro + 诊断工具）

```text
tcpdump
ethtool
iperf3
mtr
htop
bmon
jq
socat
strace
arp-scan
nmap
pciutils
usbutils
smartmontools
block-mount
lsblk
parted
sqlite3
```

再按目标仓库和内核支持加入 `irqbalance`、`bind-dig`、`nftables-json`（如确有需要且与当前 nft 变体兼容）、`perf`、`bpftool`、`kmod-tun`、`kmod-veth`、`kmod-dummy`、`kmod-vrf`（最后三项供实验，不能与生产路径混淆）。探测并报告未收录的包，不要求为可选工具自行编译整个内核。网络诊断/扫描工具仅管理员在授权网络使用。`chrony` 与系统现有 NTP 客户端二选一；不要重复运行时间同步服务。安装调试工具不意味着对用户开放 Shell。

### 2.4 在现有路由器上验证与安装

```sh
apk update
apk search -x opennds
apk search -x kmod-macvlan
apk search -x ip-full
# 先确认当前是匹配的 OpenWrt 25.12.x 与正确 feed，再执行下列安装。
apk add opennds kmod-macvlan ip-full conntrack curl ca-bundle
# 从项目已签名仓库安装其他解析好的包；安装时检查 package postinst 是否自动启动服务。
```

脚本应提供 `--dry-run`，先列出添加/移除/冲突包与磁盘消耗，再安装。不要执行 `apk upgrade` 或随意解除签名检查。核对 `apk list -I`、`/etc/apk/repositories.d/`，记录安装版本。全套固件中禁止自动启用 mwan3、pbr、透明代理、UPnP、流量卸载、全局 DNS 重定向、Docker 自动修改防火墙、自动重启 WAN 的 watchcat；需要上述功能时单独完成隔离和兼容性验收。

## 3. 现场网络配置

### 3.1 接线与地址

WAN 接校园网，LAN 接普通交换机，终端共用一个 IPv4 子网。先从控制台用 `ip -br link` 对照网卡 MAC 确认两个口。LAN 沿用现场地址，WAN 与 LAN 的地址范围须避免重叠。物理上联由 netifd 管理，每台设备使用的逻辑 WAN 由 Campus Gateway 在上联上按需创建。

### 3.2 DHCP、DNS 与无线接入

现场 LAN 为 `192.168.30.0/24`，原路由器为 `192.168.30.1`，CampusWrt 为 `192.168.30.2`。普通终端使用 DHCP 时，由一个 DHCP 服务提供 IPv4、网关和本地 DNS。维护设备可手动设置静态 IP 和网关 `192.168.30.2`，在 LuCI 登记后共用维护出口。使用 Campus Gateway 的 DNS 时，为它留出 LAN 地址上的 TCP/UDP 53，保留 dnsmasq 的 DHCP 功能。若已有 AP，将无线客户端桥接到同一 LAN，确认 OpenWrt 能分别观测手机与电脑的源 MAC。已有终端之间的通信可能直接经过交换机。

## 4. 防火墙、策略路由与 openNDS

### 4.1 基础 firewall4 配置

通过 fw4 为 LAN 上网设置静态拒绝基线。仅对当前设备和指定逻辑 WAN 开启经验证的转发许可。LAN 提供 DHCP、DNS 和 HTTPS 门户，管理员从同一 LAN 登录 LuCI，在「服务 → 校园网关」执行运维操作。rpcd 按当前会话校验读写权限。校园网上联接收合法 DHCP 回包，普通终端的上网流量必须匹配所属逻辑 WAN。单 LAN 模式启用前须验证产品门控与 fw4 的实际规则顺序。

### 4.2 Campus Gateway 动态数据平面

由 `campus-gatewayd` 唯一负责普通用户动态资源：Macvlan、DHCP、RPDB、routing table、mark、NAT、许可 map/set、流量计数器。禁止每次登录执行 `/etc/init.d/network restart`、`fw4 reload`、全局规则清空或重写 `/etc/config/network`。固定网络由 netifd 管理，动态 cwan 使用独立 netlink/udhcpc 生命周期，不混用两个所有者。

建议参数：

| 参数 | 初值 |
|---|---|
| 物理上联 | 接校园网的 WAN 口 |
| 动态设备名 | `cwan001` 至 `cwanNNN` |
| 同时分配的动态 WAN | 1–128 组，含正在分配和等待回收的出口。新配置默认 128，同时准备出口默认 4 |
| WAN MAC | 稳定随机、合法本地管理单播 MAC；数据库唯一索引；避免与任何已知真实身份冲突 |
| 路由表 ID 候选 | 12001–12128（直连），12129–12256（代理） |
| 路由 mark mask 候选 | `0xff800000`；不得覆盖 openNDS 或其他组件 bit |
| 路由规则优先级候选 | 10000–10999，查实际 RPDB 再分配 |
| 离线回收 | 所有成员确认离线后 600 s（非无流量即离线） |
| 认证状态检查 | 初始 30 s；结合上游状态有效期、抖动与速率限制调节 |

所有数值为建议值，不代表已测量。以 SPEC 的状态机为准。例：group slot 1 的 WAN 在 DHCP 得到正确上游地址/网关后安装 table 10001，mark 0x01000000/0xff800000；先放上游直连及必要的本地路由，再 default。命令形态示例：

```sh
# 只在隔离实验环境使用；变量必须来自已确认配置和 DHCP 租约
ip link add link "$WAN_PARENT" name cwan001 address "$GROUP_MAC" type macvlan mode private
ip link set cwan001 up
# 自定义 DHCP hook 必须负责租约更新、地址、路由表、DNS、冲突处理，不调用默认全局路由 hook
udhcpc -f -i cwan001 -s /usr/libexec/campus-gateway/udhcpc-hook
# 下列路由操作由 hook/daemon 完成，不是与 DHCP 客户端串行执行的生产脚本
ip route replace "$UPSTREAM_SUBNET" dev cwan001 src "$WAN_IP" table 10001
ip route replace default via "$UPSTREAM_GATEWAY" dev cwan001 table 10001
# 安装所属逻辑 WAN 所需的本地路由
ip rule add pref 10010 fwmark 0x01000000/0xff800000 lookup 10001
ip rule add pref 10011 fwmark 0x01000000/0xff800000 unreachable
```

真实 DHCP 可能使用 /32 地址、classless static routes、非直连网关或租约变化，不能假设所有上游都是 /24。创建/认证/回收按照 SPEC 的事务和回滚语义执行。DHCP 地址冲突检查、唯一 client ID、租约续期/丢失及上游 MAC/IP 绑定状态必须验证。不要使用另一个客户端的 MAC 或 IP。新租约未经重新认证确认，不继承原 ACTIVE 状态。

nftables 实现必须做到：

1. 通过受验证的设备身份分类，动态 map 选择 group/mark；保留其他组件的 mark bits，不能 `meta mark set` 覆盖整字。未绑定、失效或未知流量默认拒绝。只对正确方向设置和恢复路由 mark，确保回包经 conntrack 逆 NAT 后回到 LAN，而不是再次送回 cwan。
2. 采用明确 allowlist + 正确 `oifname` 约束预认证流量；ACTIVE 许可必须同时具备终端归属、openNDS 状态、WAN 状态及 generation。出入站均须验证组/接口/连接归属。主动撤销许可要能阻断已经 established 的连接；不可让 fw4 的通用 established accept 跳过组级守卫。删除和重分配 WAN 时定向清理对应 conntrack；不能全局 flush。
3. fw4 集成采用稳定 include（如 `/etc/nftables.d/` 对应的表内片段，或经过验证的 chain-pre/chain-post UCI include），在 `fw4 print`、`nft -c -f` 与实际链顺序下验证。动态 map 初始为空，早期 guard 默认 drop，只有 guard 和 fw4 动态门控均就绪时才恢复许可。跨 nft base chain 的 accept 不是覆盖其他链 drop 的保证，必须对真实 hook priority、openNDS 链、fw4 链逐包测试。不要通过全局 forward ACCEPT 解决插件冲突。
4. fw4 reload/openNDS restart 时，静态基线必须保持拒绝；动态规则若被清除，宁可短暂停网，不能自动放行。独立 guard 若使用自有表则不能依赖它作为唯一隔离：即使 guard 不存在，fw4 自身仍应默认拒绝动态用户出口。守护进程收到 reload/hotplug 后重新验证、原子恢复；异常退出和许可过期采用可验证的超时/监督机制，不能依赖进程退出时一定有清理回调。
5. NAT 仅针对所属 cwan、正确源设备和已批准流量；优先用按出口匹配的动态 masquerade/SNAT 规则。路由选择与 NAT 条件不一致则阻断；禁止普通用户意外从未经授权的上联路径 出口发送报文。认证、DNS、诊断程序使用已绑定的 mark/device/source 地址，且任何 fallback 都须测试。

调试命令：

```sh
fw4 print > /tmp/campus-fw4.nft
nft -c -f /tmp/campus-fw4.nft
nft -a list ruleset
ip -4 rule show
ip -4 route show table 10001
# 根据实际终端和探测目的地址进行路径验证
ip route get "$PROBE_IP" from "$CLIENT_IP" iif br-lan mark 0x01000000
conntrack -L -f ipv4
ndsctl status
ndsctl json
```

`conntrack -L`、抓包可能涉及用户隐私；只在必要的受控调试中使用并脱敏。安装任何 VPN、QoS、DNS 插件后均需复查 mark、RPDB、NAT 及上述 fail-closed 约束。

### 4.3 openNDS（仅用户区）

根据目标 APK 的默认 `/etc/config/opennds` 与 `ndsctl` 实际命令探测后修改，不能把版本不同的文档示例强行套用。下面是候选 UCI 值：

```uci
config opennds
    option auto_run '0'
    option gatewayinterface 'br-lan'
    option gatewayname 'CampusWrt'
    option gatewayport '2050'
    option allow_preemptive_authentication '1'
    # FAS 选项由 Campus Gateway 实际部署方式生成
    # fasport / faspath / fasremotefqdn / fas_secure_enabled / faskey
```

初始保持 dormant（`auto_run=0`，同时检查实际 init 状态）。只有在 FAS、本地管理身份、临时 WAN、预认证 allowlist、HTTPS 和防火墙链路通过验证后才启用 `auto_run=1`，再启动服务。不能启用 openNDS 默认 Click-to-Continue 当作校园网认证。

普通用户直接打开官方校园网 HTTPS 页面；本地 FAS 不代理校方密码、不替换官方证书、不进行 HTTPS MITM。FAS 自身使用可信 HTTPS 承载设备会话和自助纳管；依据 openNDS 安装版本选择支持的 FAS 安全模式（优先验证 HTTPS 安全模式，不能为了让页面显示而降低为无校验模式）。门户不可使用未经验证的跳转地址。对官方 Portal 及真实依赖建立最小 walled garden 并绑定预认证 WAN；不放开任意 HTTPS、公共 DNS 或其他出口。NDS 放行仅在校园网认证成功并正确安装组级许可后执行；已认领哑终端使用支持的 preemptive auth 方式授权。BinAuth/超时事件反馈给 daemon，确保 NDS 和 WAN 状态一致。CAPPORT/DHCP Option 114 若实际组件提供则可用，不重复注入相互冲突的地址。

## 5. 16C / 8GB 性能与资源基线

该平台不需要为了极致吞吐牺牲认证隔离，也不应仅因 CPU 数量多而盲目修改所有 sysctl。先记录默认配置、CPU 实际拓扑（16 可能是逻辑线程）、网卡速度/队列/RSS、IRQ 和 NUMA（若存在），测出瓶颈后再调参。

### 5.1 推荐初值与性能实验

| 项目 | 初始策略 |
|---|---|
| Flow offload | 软件和硬件均关闭；之后只允许对已验证不会绕过认证、计数和限速的路径专项评估 |
| Packet steering | A/B 测试 OpenWrt `network.globals.packet_steering=0/1/2`；默认保留原值，性能 Profile 优先测试 2（全 CPU） |
| IRQ balance | 安装，先测默认 IRQ/RSS，再验证 irqbalance 是否改善；不与人工 IRQ pinning 混用 |
| RSS 队列 | 先保留驱动默认；逐步测试与网卡队列、物理核匹配的数量，不机械设为 16 |
| conntrack | 读取现有 count/max；有压力证据时测试 `262144`，再评估 `524288`；记录 slab/内存，不无限增大 |
| Reverse path filter | 多 WAN 下检查严格 rp_filter 是否误丢包；只对需要的动态接口考虑 loose=2，核对 all 与接口取最大值的语义，保留源地址反欺骗 |
| ARP | 同网段的逻辑 WAN 须验证应答归属；按需试验 `arp_ignore=1`、`arp_announce=2`；不要盲目全局改 ARP 或固定网关邻居 |
| MTU | 使用链路实际 MTU，通常以 1500 起步；不默认启用 Jumbo Frame 或任意 MSS clamp |
| SQM | 默认关闭；存在 bufferbloat 时在实际共享物理瓶颈测试，不给每个 cwan 独立配置总带宽 |
| QoS | 后续按组 HTB/FQ-CoDel 或整链路 CAKE，区分两者的目标；不得覆盖 route mark |
| CPU governor | 如果支持，测量默认与 performance 的延迟、功耗和温度；不强制永久最高频 |

示例只读/实验命令：

```sh
cat /proc/interrupts
cat /proc/softirqs
cat /proc/net/softnet_stat
cat /proc/sys/net/netfilter/nf_conntrack_count
cat /proc/sys/net/netfilter/nf_conntrack_max
cat /proc/sys/net/ipv4/conf/all/rp_filter
ethtool -l "$WAN_PARENT"
ethtool -k "$WAN_PARENT"
ethtool -S "$WAN_PARENT"
tc -s qdisc show dev "$WAN_PARENT"
# 以下是性能 A/B 试验的候选设置，不默认自动执行；需控制台和回滚
uci set network.globals.packet_steering='2'
# 应用前检查 globals section 存在，保存旧值；网络 reload 可能影响现网
# uci commit network && /etc/init.d/network reload
# sysctl -w net.netfilter.nf_conntrack_max=262144
```

只将测试证实有收益且无副作用的参数持久化到 UCI 或 `/etc/sysctl.d/`。注意动态接口上的 sysctl 通常需随接口创建重新设置。不要同时启用 irqbalance、静态 pinning、全核 RPS 并假定一定更快；对于多队列网卡，额外 RPS 可能增加缓存迁移和延迟。不要关闭普通 NIC 的 checksum/GRO/TSO 等功能来替代 firewall flow offload 禁用；只有抓包或兼容性诊断需要时临时调整。

### 5.2 监控与磁盘

- 2 GiB rootfs 是开发基线，不用于无限存放历史数据。若 SSD 有充足空间，建议独立 ext4 数据分区（例如 8–16 GiB 起步，实际容量由管理员确认），挂载至 `/srv/campus`，使用 UUID；严禁自动重新分区。若数据盘不可用，先验证配置及持久数据库可访问，不能用空 DB 当成已有绑定并开放外网。
- 运行日志使用 logd/ring buffer；持久审计日志限额与轮转；只记录必要元数据，不保存用户校园网凭证、完整 URL 查询串或抓包长期内容。建议调试日志环形缓冲区 512 KiB–2 MiB，实际 UCI 参数与单位核实后配置；不默认开启逐包日志。
- SQLite 事务、定期一致性备份、WAL（若所选驱动支持）、按策略 checkpoint；运行时不将高频采样每包写盘。数据备份应包含组/设备配置及 schema，备份密钥独立保护。升级前生成可恢复备份。
- collectd 收集 CPU、内存、温度、网络接口、conntrack 等；动态 cwan 的高频接口历史可能产生大量文件，默认过滤或限制。长期流量以稳定 Group ID 记账，WAN 回收前结算；nft 计数器、NDS 计数、vnStat、nlbwmon 各有不同口径，不假定等同校方计费。
- Campus Gateway 暴露 active groups、allocated wans、online devices、auth failures、wan allocation duration、group bytes、blocked packets、DHCP 续期及异常恢复指标。Prometheus exporter 默认仅回环监听，使用低基数标签、不暴露用户账号/MAC 等隐私。外部 Prometheus/Grafana 优于在路由器上运行整个监控栈。

## 6. 配置文件、服务与站点应用

站点配置记录物理 WAN 设备名、LAN 设备名与本地地址、Portal 域名与证书、LuCI 的 HTTPS 端口、校方登录及探测地址和 WAN 容量。工厂镜像默认停用服务。配置前通过控制台核对 WAN 与 LAN 接线及现有 DHCP 来源。0.4.1-r1 提供单 LAN 网关、LuCI 维护设备分组和个人组 Mihomo 分流。个人组成员重新登录后恢复原组及分流设置，发布状态见[部署说明](docs/deployment.md)。

使用 procd 管理核心服务（前台运行、日志、监督、合理 respawn 限制）；启动前验证静态防火墙已生效和数据库有效；停止时首先关闭普通用户动态许可，随后清理资源。服务退出时保留现场 LAN 地址。重启时枚举实际 ifindex、租约、路由表、nft generation 并与持久状态协调，不盲信缓存。事件监听 netifd/hotplug/firewall reload/openNDS 状态变化。所有进程和路由/防火墙资源均有明确所有者；不以任意 shell 命令作为 Web 管理接口。LuCI 使用最小权限 ACL/受控 RPC，普通用户 API 独立认证授权。

Codex 应交付这些命令（具体脚本由实现生成、测试，不能只写 TODO）：

```text
make probe          # 只读探测并生成脱敏报告
make package        # SDK 构建核心及 LuCI APK
make firmware       # 生成 Developer 或指定 Profile 镜像
make test           # 单元及模拟校园网测试
make test-net       # QEMU/namespace 多 WAN 与故障测试
make plan           # 根据已确认站点参数生成 UCI/nft/服务差异，不应用
make deploy         # 仅在管理员明确指定设备和配置后执行受控部署
make verify         # 验证管理通道、认证、路由、AP、性能
make rollback       # 依据已保存快照回滚本项目的配置与资源
```

部署脚本必须支持只读检查和 dry-run，核对 LAN 地址和控制台恢复路径。变更前：保存 `sysupgrade -b /tmp/campus-prechange.tar.gz`（核对实际支持及备份内容）、单独保存 SQLite 一致性备份、UCI 文件、实际规则、已安装包清单，复制到可信外部位置；文件包含敏感配置时限制权限，不上传公共仓库。提供现场控制台与经过测试的回滚方案，必要时设定受控自动回滚窗口。切换时先安装拒绝基线，再设置接口/DHCP，再启动控制面，再接入 openNDS。所有状态变更明确记录成功或失败；不默认删除已有 LAN、WAN、AC 配置。

## 7. 验收清单与交付

在 SPEC 已有测试之外补充以下基础系统验收；使用隔离的虚拟校园网和测试账号，不对真实校园网进行未经授权的压力测试。

| ID | 事项 | 验收条件 |
|---|---|---|
| OW01 | 固件构建 | 版本、架构、镜像、签名校验、APK/kmod ABI、manifest 可追溯 |
| OW02 | 启动/网卡 | UEFI 或确认的 BIOS 可启动；8 GB/16 CPU 实际识别；全部所需网口驱动正常 |
| OW03 | 网络配置 | 所有终端经普通交换机的同一条上联到达 OpenWrt LAN；校园网连接 WAN |
| OW04 | 初始权限 | 未认证设备无法通过网关上网，管理操作要求独立管理员会话 |
| OW05 | 多账号 | 两个以上独立合法校园网 MAC/IP/会话；各组上游流量只从自己 cwan 发出 |
| OW06 | AP 兼容 | 原厂 FIT/AC 保持工作；Wi-Fi 客户端及有线终端可发现、认证、归组 |
| OW07 | DNS | 正常、预认证、WAN 失效及 DNS 解析失败时只使用设备所属逻辑 WAN |
| OW08 | 故障与重载 | daemon 被杀、DHCP 丢租约、fw4 reload、openNDS restart、接口 down、重启均 fail-closed，无 established 绕过 |
| OW09 | 生命周期 | 至少 100 次创建/回收，分别在 16、64、128 个并发 WAN 下测试；后者失败需报告瓶颈，不盲目上线 |
| OW10 | 插件 | 逐个启用选定监控/VPN/QoS/DNS 插件，验证路由、mark、NAT、防火墙、DNS 不串线 |
| OW11 | 性能 | 分别测裸转发、Macvlan+NAT、NDS+完整策略；1/8/16 并发组；报告 TCP 吞吐、UDP 丢包、RTT p50/p95/p99、CPU/softirq、内存、WAN 分配时间；物理线速未知，不预设保证 |
| OW12 | 回滚 | 旧管理入口或现场恢复可用，配置备份及恢复实际成功，不损坏其他网络 |
| OW13 | 设备归属 | 拒绝已观测到的配对冲突和跨组越权，记录普通交换机内部转发的范围 |
| OW14 | 存储与升级 | 重启持久化、磁盘满/数据盘不可用时阻断用户放行、可恢复 DB、升级后重验上游认证 |

测试性能必须说明网卡线速、CPU/虚拟化条件、包长、流数、测试拓扑、是否 SQM/flow offload；不能将单流 iperf3 结果等价于真实校园网性能。虚拟环境通过不等于真实校园网通过。输出 `docs/deployment-report.md`：每项标记 implemented / tested-in-lab / tested-on-campus / blocked，以及原始测试记录与待确认事项。

最终交付：固件构建脚本、三个 Profile 包清单及锁文件、签名 APK、目标镜像和 SHA256、站点配置模板、安全安装/升级/回滚脚本、实际接口映射报告、兼容性矩阵、测试报告、README。保持一个简单的项目仓库，不 Fork 整个 OpenWrt；高级插件按需集成，不让其成为核心认证路径的硬依赖。

## 8. 官方参考（开发时以锁定版本及实机为准）

- x86/64 25.12.6 固件、SDK、ImageBuilder、校验文件：https://downloads.openwrt.org/releases/25.12.6/targets/x86/64/
- 官方 x86_64 LuCI 软件仓库：https://downloads.openwrt.org/releases/25.12.6/packages/x86_64/luci/
- apk：https://openwrt.org/docs/guide-user/additional-software/apk
- ImageBuilder：https://openwrt.org/docs/guide-user/additional-software/imagebuilder （若站点反爬导致无法访问，使用随 ImageBuilder 提供的 make help/Makefile 验证）
- SDK：https://openwrt.org/docs/guide-developer/toolchain/using_the_sdk
- UCI network：https://openwrt.org/docs/guide-user/network/network_configuration
- UCI firewall：https://openwrt.org/docs/guide-user/firewall/firewall_configuration
- DHCP/DNS：https://openwrt.org/docs/guide-user/base-system/dhcp_configuration
- fw4 wildcard 测试：https://git.openwrt.org/project/firewall4/tree/tests/02_zones/04_wildcard_devices
- openNDS 安装：https://opennds.readthedocs.io/en/stable/install.html
- openNDS FAS：https://github.com/openNDS/openNDS/blob/master/docs/source/fas.rst
- openNDS 配置：https://github.com/openNDS/openNDS/blob/master/docs/source/config.rst
- Linux IP sysctl：https://docs.kernel.org/networking/ip-sysctl.html

本文是实施规范及命令模板，不是已运行的固件或对现场设备验证过的配置。仍须确认真实 NIC/端口、磁盘、AC 数据转发、官方 Portal 依赖和实际包版本。默认资源、网段、路由标记、性能参数均为初始设计决策，不代表现场实测结果。
