# BitWebRouter · Campus Gateway

接线为校园网接 WAN、普通交换机接 LAN。BitWebRouter 的用户网段为 `192.168.20.0/24`，网关为 `192.168.20.1`。Campus Gateway 按设备 MAC 分配逻辑 WAN，用户直接在校园网官方页面登录，也可输入另一台设备的 IP 或 MAC 共享自己的出口。连续 10 分钟没有在线成员的 WAN 自动回收。[BitWebRouter 现场配置](sites/BitWebRouter/README.md)

镜像默认使用 Material 主题和简体中文。管理员登录 OpenWrt 后，在 **LuCI → 服务 → 校园网关** 查看网关状态或断开指定出口。普通用户在设备门户 `/portal` 登录校园网和自助纳管。主设备可在「我的 WAN · 代理与分流」导入自己的 HTTPS 节点订阅或 Clash YAML，启用 Mihomo 后从本地 metacubexd 面板切换节点。个人组内所有在线且配对有效的成员都能同时打开学校登录页，等待登录期间没有倒计时。一台设备完成校园认证、网关验证该 WAN 已联网后，全组共享出口。即使网关服务重启或 WAN 已回收，也会恢复原组、Clash 配置、启用状态和上次选择的可用节点。

维护设备可以保留自己的静态 IP，由管理员登记并指定一台设备自动登录校园网，同组共用一个独立出口。[维护设备设置](docs/deployment.md#维护设备共用一个-wan)

0.5.0-r3 支持最多 128 个按需创建的 WAN 组。运行 `make gateway-package` 后，核心服务和 LuCI 插件的 APK 会生成在 `dist/gateway/`。实验镜像默认停用，填写站点参数后启用。构建、启用和回滚见 [实验部署](docs/deployment.md)，校园网接入参数见 [Provider 配置](docs/campus-provider.md)，验收状态见 [测试报告](docs/test-report.md)。

## 现场拓扑：两个校园网出口共用一个 LAN

![BitWebRouter 经 ESXi 上联校园网，老路由器经自己的 WAN 自动登录 BITWEB，两台路由器的 LAN 口接入同一交换网络](docs/images/bitwebrouter-topology.svg)

**BitWebRouter** 运行在 ESXi 上，通过宿主机的 `vmnic1` 接入校园网，通过 `vmnic0` 接入 LAN。它为用户设备分配 `192.168.20.100–192.168.20.249`，默认网关为 `192.168.20.1`。设备组在这条校园网上联上各自使用逻辑 WAN。

**老路由器** 的 LAN 地址为 `192.168.30.1`，DHCP 已关闭。以它为默认网关的设备通过它自己的 WAN 访问校园网，由老路由器自动登录 BITWEB。

| 30 网段设备 | LAN 地址 |
|---|---|
| 老路由器 | `192.168.30.1` |
| BitWebRouter（`br-lan` 附加地址） | `192.168.30.2` |
| ESXi 管理接口 | `192.168.30.3` |
| NAS | `192.168.30.4` |
| Git 服务器 | `192.168.30.5` |
| dreamchaser-bbs | `192.168.30.7` |
| 部署服务器 | `192.168.30.254` |

两个 IPv4 子网共用一个二层广播域。老路由器已将目的为 `192.168.20.0/24` 的流量指向 `192.168.30.2`，BitWebRouter 当前未启用两网段的双向转发。[现场配置与访问验证](sites/BitWebRouter/README.md) · [高清拓扑图](docs/images/bitwebrouter-topology.png)

## 一个 LAN 如何共享多个校园网出口

![手机和笔记本共用 cwan001，台式机使用 cwan002；三台设备接同一交换机，两组共用物理上联 eth1](docs/images/device-groups.png)

设手机和笔记本都从 LAN 获得 `192.168.20.x` 地址，默认网关都是 `192.168.20.1`。OpenWrt 在 `br-lan` 上读取 DHCP 租约，并用 ARP 应答确认当前的 **MAC 与 IP 配对**。手机打开门户后，网关找到它所属的组；首次独立连接时，就为它分配一个组。整个过程只需要一个 LAN 口，普通交换机无需配置 VLAN。[设备识别](gateway/lan.go) · [组与出口的分配](gateway/service.go)

第 1 组需要出口时，网关在校园网卡 `eth1` 上创建 macvlan 子接口 `cwan001`。它使用该组自己的 MAC，通过独立的 `udhcpc` 向校园网申请地址。手机纳管笔记本后，两台设备保留各自的 LAN 地址，共用这份校园网租约。第三台设备独立登录时使用另一条逻辑 WAN，例如 `cwan002`。校园网看到的是各组的出口地址。[逻辑接口与 DHCP 客户端](gateway/linux.go)

### 直连时，一个包怎么走？

![直连出站路径依次经过 br-lan、nftables 打标、ip rule 查表 12001，以及 cwan001 出口上的 SNAT](docs/images/policy-routing.png)

以第 1 组的手机访问外网为例：

1. **识别来源。** 包从 `br-lan` 进入，nftables 匹配源 MAC、源 IPv4 和有效的在线记录，再把组号写入当前包的 `meta mark`。
2. **选择出口。** Linux 的策略路由规则 `ip rule` 根据标记选中表 `12001`。这张表的默认路由指定 `cwan001`。
3. **检查权限。** 转发规则核对进出接口、设备配对和认证状态。允许转发时，将组号写入连接的 `ct mark`。在 BitWebRouter 现场，等待认证的设备可以经本组 WAN 打开深澜页面 `10.0.0.55:80`；只有本组 WAN 的 HTTPS 联网探测得到 204 并取得本地转发许可后，才放行普通上网流量。这样，学校登录请求和登录后的连接走同一个出口。
4. **转换地址并接收回包。** 出站时，SNAT 将手机的 LAN 源地址改为本组的校园网地址。回包到达后，conntrack 将目的地址还原为手机的 LAN 地址；防火墙检查它属于本组已放行的连接，再发回 `br-lan`。因此 `meta mark` 用于本次查表，`ct mark` 用于识别同一连接及其回包。[转发与 NAT 规则](gateway/policy.go) · [按 WAN 探测认证状态](gateway/provider.go)

### 路由表具体怎么配？

#### 从 Linux 看，一张表能管多少设备？

路由表回答的是“去这个目的 IP，下一步交给谁，从哪个接口发”。例如，一台 Linux 路由器的主表 `main` 可以同时有以下三条路由：

| 目的前缀 | 内核的转发决定 |
|---|---|
| `10.20.0.0/16` | 从办公网接口 `eth0` 直接送达 |
| `10.30.0.0/16` | 从实验室接口 `eth1` 直接送达 |
| `default` | 从 `eth2` 发给上游网关 `192.0.2.1` |

发往 `10.20.3.8` 的包同时匹配办公网前缀和默认路由，内核选更具体的办公网前缀。即使办公网有 100 台终端，同一条路由也能覆盖它们。选中 `eth0` 后，内核再通过邻居表和 ARP 找到目标的以太网 MAC。如果路由指定了上游网关，内核查的是网关的 MAC。一张主表也可以包含指向 100 个接口的路由。Linux 另有内核维护的 `local` 表，用来识别本机地址等特殊目的地。[ip-route(8)](https://man7.org/linux/man-pages/man8/ip-route.8.html)

**什么时候会用到 100 张表？** 假设一台 Linux 网关服务 100 个 VPN 租户，甲乙两家都使用 `10.0.0.0/24`。去 `10.0.0.8` 的包，来自甲公司就该走甲的隧道，来自乙公司就该走乙的隧道。可以给每个租户配置一个 VRF（独立路由域），将其接入接口归入这个 VRF，关联一张路由表。于是甲的表写 `10.0.0.0/24 dev tun-a`，乙的表写 `10.0.0.0/24 dev tun-b`。入口确定租户，租户确定查哪张表，表里的目的前缀确定出接口。这样，同一个 IP 可以在 100 个租户中各有自己的去向。[Linux 内核 VRF 文档](https://docs.kernel.org/networking/vrf.html) · [ip-rule(8)](https://man7.org/linux/man-pages/man8/ip-rule.8.html)

#### BitWebRouter 如何给设备选表？

![手机和笔记本同属第 1 组，共用表 12001 和 cwan001。台式机属于第 2 组，使用表 12002 和 cwan002。两个出口都经 eth1 接入校园网。](docs/images/device-route-tables.png)

假设手机 `192.168.20.101` 纳管了笔记本 `192.168.20.102`，台式机 `192.168.20.103` 则独立登录。三台设备都把外网流量交给同一个网关 `192.168.20.1`。OpenWrt 根据设备的 MAC 和当前 IP 找到所属组，再按组选择路由表。手机和笔记本查同一张表 `12001`，默认路由指向 `cwan001`。台式机查表 `12002`，默认路由指向 `cwan002`。这些表都在同一台 OpenWrt 内，表号只用于标识一组路由。128 是可用 WAN 槽位的上限，逻辑出口按需创建。

![同一部手机从 eth0 接入 br-lan。关闭 Clash 时查表 12001；开启后先查表 12129 进入 cgt001，Mihomo 的新连接经 veth 返回，再查表 12001。两种路径都从 cwan001 经 eth1 出站。](docs/images/phone-routing.png)

顺着手机访问网站的路径看，**表 `12001` 的默认出口是本组校园网接口 `cwan001`，表 `12129` 的默认出口是本组 TUN 接口 `cgt001`**。关闭 Clash 时只需前一张组表。开启后，策略规则让手机的普通上网流量先查表 `12129`，经 TUN 交给 Mihomo。Mihomo 再建立到网站或代理节点的新连接，经一对虚拟以太网接口（veth）回到 OpenWrt，由表 `12001` 选中原来的校园网出口。

图中的 `eth0` 和 `eth1` 是 BitWebRouter 虚拟机看到的两张网卡。接交换机的线插在 ESXi 宿主机的 `vmnic0`，经虚拟交换机接到 `eth0`，它是 LAN 网桥 `br-lan` 的成员。另一侧的 `cwan001` 和 `cwan002` 都建在 `eth1` 上，经 ESXi 的 `wan_conn` 端口组共用 `vmnic1` 上的校园网线。[ESXi 接线与接口对应关系](sites/BitWebRouter/README.md)

<details>
<summary>查看表号和标记的计算方式、实际路由示例与查表命令</summary>

以下按 **0.5.0 的默认配置**说明。`s` 是正在使用的 WAN 槽号，取值为 1 至 128。路由表号与规则优先级分别编号，`ip rule` 的优先级数值越小越先匹配。[默认参数](gateway/config.go) · [直连路由安装](gateway/linux.go) · [代理路由安装](gateway/proxy_runtime.go)

| 项目 | 计算方式 | 第 1 组 | 第 2 组 |
|---|---|---|---|
| 直连表 | `12000 + s` | `12001` | `12002` |
| 直连标记 | `s << 24` | `0x01000000` | `0x02000000` |
| 查表规则优先级 | `12000 + 2 × s` | `12002` | `12004` |
| Clash 接管表 | `12000 + 128 + s` | `12129` | `12130` |
| Clash 接管标记 | 直连标记按位或 `0x00800000` | `0x01800000` | `0x02800000` |

假设学校给 `cwan001` 分配了 `10.4.58.203/23`，网关为 `10.4.58.1`。生成的直连表和策略规则等价于：

```text
# ip -4 route show table 12001
10.4.58.0/23 dev cwan001 scope link src 10.4.58.203
default via 10.4.58.1 dev cwan001 src 10.4.58.203

# ip -4 rule show（仅列出第 1 组的直连规则）
12002: from all fwmark 0x01000000/0xff800000 lookup 12001
12003: from all fwmark 0x01000000/0xff800000 unreachable
```

即使两组从学校拿到**相同的上游网关**，各自的表也会指定不同的出口设备。给 macvlan 配地址时，服务使用 `noprefixroute`，避免在主路由表中反复添加同一条校园网段路由。如果组表缺少可用路由，下一条匹配的 `unreachable` 规则会终止查找，防止流量落到路由器自身的默认 WAN。

在已有第 1 组租约的 OpenWrt 上，可用以下只读命令对照接口、规则和内核最终选择的出口。最后一条应返回 `dev cwan001`；它验证选路，校园认证状态还需通过联网探测确认。

```sh
ip -d link show dev cwan001
ip -4 rule show
ip -4 route show table 12001
ip -4 route get 202.69.4.32 mark 0x01000000
```

</details>

### 开启 Clash 后，为什么要选两次路？

![第一组设备经表 12129 和 TUN cgt001 进入 Mihomo；Mihomo 的出站连接经 veth、表 12001 和 cwan001 发往校园网](docs/images/clash-routing.png)

**第一次选路把应用流量交给 Mihomo。** 第 1 组的普通上网流量带上 `0x01800000` 标记，表 `12129` 的默认路由指向 TUN 设备 `cgt001`。Mihomo 从 TUN 读取数据，按该组的配置决定直连或使用代理节点。

**第二次选路把 Mihomo 的出站连接送回本组 WAN。** 每组 Mihomo 运行在独立的 Linux 网络命名空间里。它发起的连接通过一对 veth 接口回到 OpenWrt，获得直连标记 `0x01000000`，再查表 `12001`，从 `cwan001` 发出。因此选择 `DIRECT` 仍使用本组校园网出口；选择代理节点时，到节点的连接也使用同一出口。学校登录目标有单独的直连规则。[TUN 和网络命名空间](gateway/proxy_runtime.go) · [代理流量的标记和权限](gateway/proxy_policy.go)

## 镜像与构建

Developer 启动底座和实验镜像均使用 UEFI、2048 MiB ext4 根分区和 PVSCSI 磁盘。

| 产物 | 用途 |
| --- | --- |
| `*-uefi.vmdk` | 导入 ESXi VMFS 的源磁盘 |
| `*-uefi.img.gz` | 同一 UEFI 磁盘的 gzip 原始镜像 |
| `SHA256SUMS` | 磁盘、manifest 和构建记录的校验值 |
| `packages.lock`、`repository-indexes.sha256` | 三档 APK 的版本、来源、SHA256 和官方签名索引摘要 |

产物位于 `dist/campuswrt-25.12.6-developer-bootstrap-x86-64-uefi/`。在构建目录所在的 x86-64 Linux 上以普通用户运行，依赖 Bash、GNU make、GNU awk、Python 3.11+、GNU tar、zstd、GnuPG、curl、util-linux、gdisk 和 `qemu-img`，以及 ImageBuilder 自检列出的工具。

```sh
make firmware                      # 默认 Developer
make firmware PROFILE=core        # 可选 Core
make firmware PROFILE=pro         # 可选 Pro
make firmware OFFLINE=1            # 使用同一组已缓存的索引和 APK
make test-firmware                 # 本地 Developer UEFI 测试
```

首次下载使用 OpenWrt 官方仓库。若构建环境限制网络，先在能下载的环境运行 `python3 firmware/build.py --prepare-only`。现有缓存已经归档在 `dist/campuswrt-25.12.6-offline-build-inputs.tar.zst`，可从项目根目录解包恢复 `build/upstream/` 和 `build/cache/`。保留缓存和项目源码可离线重建同一组软件包。ImageBuilder 的输出和 VMDK 容器标识可能随重建变化。受限沙箱需允许 ImageBuilder 的 fakeroot 本地套接字。

本地测试使用 QEMU x86_64、带 PVSCSI DXE 的 OVMF 和 Python `pexpect`。已验证的 OVMF 是 Ubuntu Jammy 的 `2022.02-3ubuntu0.22.04.7`，本机解包于 `build/qemu/jammy/`。可以用 `QEMU` 和 `OVMF_DIR` 指向自备的二进制及固件目录。使用 QEMU TCG 和隔离虚拟网络，写入落在临时 QCOW2。 [Ubuntu OVMF 包](https://packages.ubuntu.com/jammy/all/ovmf/download)

## 导入 ESXi 6.7

1. 在本机对交付目录运行 `sha256sum -c SHA256SUMS`。将 `*-uefi.vmdk` 上传到目标 VMFS 数据存储上的新目录。在 ESXi Shell 或已授权的管理 SSH 会话里进入该目录，确认目标文件名可用后运行以下命令。

   ```sh
   vmkfstools -i campuswrt-25.12.6-developer-bootstrap-x86-64-uefi.vmdk campuswrt-system.vmdk -d thin
   ```

2. 在 ESXi 建立新虚拟机，选择 ESXi 6.7 兼容级别（虚拟硬件版本 14）和通用 64 位 Linux。引导方式选 **EFI**，关闭 **Secure Boot**。添加 **VMware Paravirtual** SCSI 控制器，把转换后的 `campuswrt-system.vmdk` 作为现有硬盘挂到 `SCSI (0:0)`。CPU、内存按宿主机可用资源分配，隔离验收可用 4 vCPU、2 GiB。 [虚拟硬件兼容表](https://knowledge.broadcom.com/external/article/312100/esxi-hosts-and-compatible-virtual-machin.html) · [VMFS 磁盘导入](https://knowledge.broadcom.com/external/article/343140/cloning-and-converting-virtual-machine-d.html)

3. 在新 VM 中配置两张 **VMXNET3**，分别连接 LAN 和校园网上联。通过 VM 控制台设置密码，并按虚拟网卡 MAC 核对来宾中的 LAN、WAN 口序。首次启动测试在隔离环境进行。

4. 验证校园网一侧能收发各逻辑 WAN 的 MAC，且 LAN 上不同终端的 MAC 能从同一个入口观测到。真实 ESXi 与校园网验证进度见[测试记录](docs/test-report.md)。

保留原虚拟机和配置备份。需要退回时，在确认控制台可用后关闭测试 VM 并恢复旧 VM 的网络接入，避免新旧路由和 DHCP 同时连接到同一网段。当前启动盘是新 VM 的 bootstrap，用于隔离测试。现场升级需单独验证原盘分区、配置备份和管理路径。

现场测试范围和本机构建结果见 [部署报告](docs/deployment-report.md)。
