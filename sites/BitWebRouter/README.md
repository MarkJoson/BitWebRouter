# BitWebRouter 现场配置

当前安装的网关核心和 LuCI 插件均为 **`0.6.0-r1`**。升级至数据库 schema 5 后已核对原有设备归组、维护登录角色、出口 MAC 和 Clash 配置。现场 DHCP 测试客户端 `BitWebRouter-test` 取得 `192.168.20.180`，直接访问学校登录页得到 HTTP 200。在客户端停用域名解析后，纯 IP 门户仍显示该设备名和出口 MAC。LuCI 登录表单和 metacubexd 面板文件均可访问。

此前 r5 的现场测试客户端 `192.168.20.123` 在 DNS 无法解析门户域名时，通过 `http://192.168.20.1/portal` 打开了设备门户并建立了本机会话。也验证了 LuCI 登录表单和学校登录页。

此前 r4 版本验证了 DHCP 自动分配。单 LAN 设备通过 DHCP 上线且配对确认后，网关自动准备所属组的出口。现场新客户端取得 `192.168.20.118`，直接请求学校地址，最终在 `http://10.0.0.55/srun_portal_pc` 收到 HTTP 200。此前该客户端未访问设备门户。随后验证了 HTTP LuCI 登录表单。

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
| 用户门户 | `http://192.168.20.1/portal`，可由任何 DNS 配置的 20 网段设备访问 |
| 校园认证 | 深澜入口 `http://10.0.0.55/index_8.html`，预认证转发目标为 `10.0.0.55:80` |
| 管理界面 | `http://192.168.20.1/cgi-bin/luci/`，简体中文，Material 主题 |
| 开机启动 | `campus-gateway`、`dnsmasq`、`firewall` 和 `uhttpd` 均已启用 |

从 20 网段打开 `http://192.168.20.1/` 即可进入 LuCI。uhttpd 只监听 `192.168.20.1:80`，管理员密码和会话通过局域网明文传输。将[门户入口文件](www/portal/index.html)安装到 `/www/portal/index.html`，浏览器会转到同一 IP 的 `8080` 端口。站点将网关自身的 HTTP 请求交给 LuCI，其他目的地址继续按原有 openNDS 策略处理。恢复站点时需将 [LuCI 的 fw4 规则](etc/nftables.d/80-site-luci.nft) 安装到 `/etc/nftables.d/80-site-luci.nft`。

openNDS 10.3.1 启动时检查 LAN 地址，原版遇到同一个接口有两个 IPv4 地址就会退出。现场使用[主地址选择补丁](opennds-primary-lan.patch)，只在确认 `192.168.20.1/24` 属于 `br-lan` 时将它用作门户地址。重装或升级 openNDS 后需要核对这处适配。

## 配置文件

- [config.json](config.json) 对应设备上的 `/etc/campus-gateway/config.json`，两份文件的 SHA-256 均为 `5f8f4e322553f114244c59d96f0e4d593615be23203666c52de611b22efaa9bc`。其中证书及 FAS 密钥字段保存的是设备内路径。
- [openwrt-uci.txt](openwrt-uci.txt) 是网络、DHCP、防火墙区域、LuCI、uhttpd、系统和 openNDS 的站点选项摘录，采用 `uci show` 的输出格式，供逐项比对。
- [nftables.d](nftables.d/) 按设备上 `/usr/share/nftables.d/` 的目录结构保存了四个静态规则文件。升级时应由目标版本的 `campus-gatewayd site --apply` 生成规则，0.5.0 使用新的路由标记掩码。

私钥、FAS 密钥值、SQLite 设备绑定和个人 Clash 订阅由现场设备保管。此目录用于版本对照，恢复用户数据需要单独的受保护备份。
