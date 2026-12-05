# BitWebRouter 现场配置

2026-12-05 北京时间 15:29 通过 ESXi 控制台复核：核心服务和 LuCI 插件均为 `0.5.0-r3`，运行容量为 128 个 WAN，同时准备上限为 4。个人组的有效在线成员可同时打开学校登录页。现场 LAN 客户端经本组 WAN 访问深澜入口，跳转到 `/srun_portal_pc` 后返回 HTTP 200。

凌晨 02:00 的维护完成了系统盘扩容，软件升级在 ESXi 开机命令超时后中断。当天在运行中的虚拟机内完成软件升级，保留设备绑定、WAN 身份和 Clash 配置。

## 网络和虚拟机

![BitWebRouter 现场网络拓扑](../../docs/images/bitwebrouter-topology.svg)

BitWebRouter 和老路由器各自通过 WAN 接入校园网，两个 LAN 口接入同一个交换网络。老路由器的 LAN 地址为 `192.168.30.1`，已配置 BITWEB 自动登录，DHCP 已关闭。

| 项目 | 现场值 |
|---|---|
| ESXi | 管理地址 `192.168.30.3`，虚拟机 `BitWebRouter`（ID 7），8 vCPU，8 GiB 内存 |
| 系统盘 | SCSI 0:0，33,554,432 个 512 字节扇区，16 GiB |
| LAN | `vmnic0 → vSwitch0 → VM Network → eth0 → br-lan`，E1000，MAC `00:0c:29:c8:0e:45`，网关 `192.168.20.1/24` |
| 老网段接入 | `lan30` 复用 `br-lan`，附加地址为 `192.168.30.2/24`。老路由将目的为 `192.168.20.0/24` 的流量经 LAN 转给 `192.168.30.2`。两网段未启用双向转发。现场抓包确认，来自 `192.168.30.7` 的 LuCI 和 ping 请求到达 BitWebRouter 后被入站规则丢弃。 |
| 校园网上联 | `vmnic1 → Bitweb校园 → wan_conn → eth1`，E1000，MAC `00:0c:29:c8:0e:4f`，IPv4 由校园网 DHCP 分配 |
| ESXi 端口组 | 两个端口组的 VLAN ID 均为 0。`wan_conn` 允许混杂模式和伪传输，MAC 地址更改策略为拒绝 |
| LAN DHCP | dnsmasq 分配 `192.168.20.100–192.168.20.249`，租期 12 小时，发布 DNS `192.168.20.1`。dnsmasq 的 DNS 端口设为 0，LAN DNS 由 Campus Gateway 提供 |
| 用户门户 | `http://bitwebrouter.lan:8080/portal`；OpenWrt 的 `/etc/hosts` 含 `192.168.20.1 bitwebrouter.lan` |
| 校园认证 | 深澜入口 `http://10.0.0.55/index_8.html`，预认证转发目标为 `10.0.0.55:80` |
| 管理界面 | `https://192.168.20.1/cgi-bin/luci/`，简体中文，Material 主题 |
| 开机启动 | `campus-gateway`、`dnsmasq`、`firewall` 和 `uhttpd` 均已启用 |

现场 uhttpd 监听 IPv4/IPv6 的 80 和 443，`redirect_https=0`。站点的 fw4 输入规则在 `br-lan` 上放行 TCP 443 和 8080，80 不在该放行列表。用户门户由 Campus Gateway 单独监听 `192.168.20.1:8080`。

## 配置文件

- [config.json](config.json) 对应设备上的 `/etc/campus-gateway/config.json`，两份文件的 SHA-256 均为 `9f16d68100d193a4f1d495ad746bdb208de1f356226980f90ddd1766d608d346`。其中证书及 FAS 密钥字段保存的是设备内路径。
- [openwrt-uci.txt](openwrt-uci.txt) 是网络、DHCP、防火墙区域、LuCI、uhttpd、系统和 openNDS 的站点选项摘录，采用 `uci show` 的输出格式，供逐项比对。
- [nftables.d](nftables.d/) 按设备上 `/usr/share/nftables.d/` 的目录结构保存了四个静态规则文件。升级时应由目标版本的 `campus-gatewayd site --apply` 生成规则，0.5.0 使用新的路由标记掩码。

私钥、FAS 密钥值、SQLite 设备绑定和个人 Clash 订阅由现场设备保管。此目录用于版本对照，恢复用户数据需要单独的受保护备份。
