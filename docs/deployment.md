# Campus Gateway 实验部署与回滚

## 工件

Developer 实验镜像基于 OpenWrt 25.12.6 x86/64。实验镜像默认不启用 Campus Gateway、openNDS、LuCI 或 SSH。APK 也可安装到匹配版本的 Developer 启动底座。独立安装须先在该启动项添加 `module_blacklist=nft_flow_offload` 并重启。实验镜像已包含此参数，防止 openNDS 10.3.1 自建的 flowtable 绕过逐包撤权。签名用于验证指定构建的实验工件，安装前通过可信渠道核对校验清单和签名公钥指纹。

```sh
make test-gateway
make gateway-package
make gateway-image OFFLINE=1
make test-gateway-vm
```

构建工具为 Go 1.26、Python 3.11+、OpenSSL 和原固件构建依赖。首次准备需取回 Go 模块及新增加的签名 APK 依赖。已有缓存的情况下可离线重建。构建密钥默认保存在忽略的 `build/gateway/signing/`。团队构建可通过 `CAMPUS_SIGNING_KEY` 指定专用私钥。

## 导入镜像

优先在隔离 QEMU 环境试用。ESXi 6.7 采用 UEFI 和 PVSCSI。先核对实验镜像目录的 `SHA256SUMS`，再将 VMDK 导入新虚拟机的数据存储目录。导入及网卡核对流程沿用启动底座文档。[ESXi 导入说明](../README.md#导入-esxi-67)

```sh
vmkfstools -i campuswrt-25.12.6-developer-gateway-lab-x86-64-uefi.vmdk campuswrt-gateway-system.vmdk -d thin
```

## 单 LAN 部署

Developer 实验镜像已预装核心服务和 LuCI 插件。在已有 LuCI 的匹配 x86/64 系统上安装时，先将核验过的签名公钥放入 `/etc/apk/keys/`，然后在两个安装包所在目录执行以下命令。

```sh
apk verify ./campus-gateway-0.6.0-r1.apk ./luci-app-campus-gateway-0.6.0-r1.apk
apk add ./campus-gateway-0.6.0-r1.apk ./luci-app-campus-gateway-0.6.0-r1.apk
```

从已应用站点配置的 0.1.1、0.2 或 0.3 系列 升级时，先从控制台停止服务，备份 `/etc/campus-gateway/`（含设备绑定数据库）及自定义状态目录，然后**在安装新包前**执行 `campus-gatewayd site --rollback`。升级后按下方步骤重新应用站点配置，以更新 openNDS 的设备配对文件及 fw4 规则。0.4.1 首次启动时自动将 SQLite 升级至 schema 4，保留已有归组、订阅和启用状态。此前版本的面板选择仅存于临时目录，升级后第一次选定节点时写入数据库。降级时恢复升级前备份的数据库。旧配置可以继续读取，之前单独设置的管理密码可从配置中移除。

1. WAN 接校园网，LAN 接普通交换机。用控制台核对网卡 MAC、现有 LAN 地址和 DHCP 来源。LAN 的 DHCP 发布网关和本地 DNS 地址，给产品的 DNS 服务留出 TCP/UDP 53。[现场接线记录模板](../firmware/site.example.json)
2. 在浏览器中用 OpenWrt 账号登录 LuCI，打开 **服务 → 校园网关**。BitWebRouter 的 LAN 地址为 `192.168.20.1`，入口是 `http://192.168.20.1/cgi-bin/luci/admin/services/campus-gateway`。使用实验镜像时，先从控制台用 `passwd` 设置 root 密码，配置 uhttpd 的 HTTPS 证书，再执行 `/etc/init.d/uhttpd start`，需要开机启动时执行 `/etc/init.d/uhttpd enable`。默认配置下插件会显示“服务已停用”。
3. 准备用户门户域名、用于 HTTPS 的受信证书、随机 FAS 密钥（32–128 个字母、数字、下划线或连字符），以及学校的登录和探测地址。让门户域名解析到 LAN 地址，路由器自身也须能解析此域名供 openNDS 使用。[校园网适配参数](campus-provider.md)
4. 备份原配置，参考[单 LAN 示例](../openwrt/config.example.json)填写 `/etc/campus-gateway/config.json` 中的 `uplink`、`users_bridge`、`users`、`lease_file` 和站点认证参数。将历史配置字段 `luci_https_port` 填为 uhttpd 实际的管理端口。BitWebRouter 使用 HTTP 80，并安装[网关地址的 openNDS 例外规则](../sites/BitWebRouter/etc/nftables.d/80-site-luci.nft)。默认值为 443，用户门户默认使用 HTTPS 8443。BitWebRouter 设置 `portal_http: true` 和 `portal_port: 8080`，将[门户入口文件](../sites/BitWebRouter/www/portal/index.html)安装到 `/www/portal/index.html` 后，设备可打开 `http://192.168.20.1/portal`。浏览器随后从 `http://192.168.20.1:8080/portal` 加载门户和 API，全程使用 IP。HTTP 模式下门户会话、订阅和配置经过 LAN 时以明文传输。
5. 将 `enabled` 设为 `true`，运行 `campus-gatewayd site` 预检，然后执行 `campus-gatewayd site --apply` 和 `/etc/init.d/campus-gateway start`。在 LuCI 查看在线设备、纳管记录和已分配的出口，或从控制台执行 `ubus call campus-gateway status`。验证完成后可用 `/etc/init.d/campus-gateway enable` 配置开机启动。
6. 让同一交换机下的两台新设备通过 DHCP 获取地址，从 LuCI 确认网关自动分配了两个出口。直接打开学校登录页，分别登录并核对出口。再从其中一台纳管第三台设备，检查出口共享、配对变化撤权及空 WAN 回收。LuCI 中的“断开整个出口”会断开该 WAN 下所有成员的校园网连接。

## 128 个 WAN 组

0.5.0 支持 `max_wans` 取 1–128，默认 128。已有站点文件显式配置的容量会继续生效；需扩容的站点将该值改为 128。维护组占一个出口，组内多个成员共享一个出口。`max_pending` 默认仍为 4，只统计正在分配或首次检查的出口。已准备好、等待用户登录的 WAN 只占总容量。组内在线有效成员可同时登录，学校登录页持续可用。工作接口和校园网租约按需创建。每个启用分流的活动组各用一个 Mihomo 进程，磁盘扩容和并发代理的内存容量需要分别核算。

从已启用的 0.4.2 升级时，保留配置和状态数据库，在维护窗口执行 `campus-gatewayd site --rollback`，安装已验签的新版 APK，再用原站点配置重新执行 `campus-gatewayd site --apply` 并启动服务。站点 JSON 须允许门户进程 `campus-portal` 读取，密钥仍在各自的受限文件内。旧版若留下占用门户端口的孤儿进程，核实可执行文件、参数和父进程后清理。用 `campus-gatewayd doctor` 核对 `wan_capacity`，从 LAN 测试 DHCP、本地门户和学校认证入口。

## 个人组重新登录

默认所有成员离线满 10 分钟后，网关回收运行中的 WAN 并保留组配置。主设备或配对仍有效的成员下次通过 DHCP 上线时，网关自动恢复原组。若学校要求重新认证，任一有效成员可直接登录学校，成功后在线组员共用出口。主设备继续负责改订阅、选节点和管理成员。个人组和维护组均按 MAC 登记。确认新 IP 后，网关撤销旧 IP 的转发许可和连接，同一 MAC 自动恢复所属组。更换 MAC 的设备需要单独纳管。

组主可开启「保留 WAN 30 天」。空组继续占用一个 WAN 槽位并续租。组内有人在线且校园网验证通过时刷新截止时间。全组离线时，到期或学校明确要求重新登录即释放 WAN；探测超时不会被判定为学校踢下线。组主重置出口会轮换随机 MAC、重新申请上游地址并保留组配置。学校可能仍分配同一 IP。

0.6.0 首次启动会将 SQLite 升级至 schema 5。升级前备份组数据库，退回 0.5.x 时配套恢复升级前的数据库。

## 维护设备共用一个 WAN

BitWebRouter 使用 `192.168.20.1/24`，LAN DHCP 已开启。管理员在「服务 → 校园网关 → 维护设备」点击「添加维护设备」，输入设备已有的静态 IPv4 地址。设备在线时可以留空 MAC，让网关在 LAN 上通过 ARP 探测。离线登记时填写 MAC，上线后再核对。设备的默认网关和 DNS 应指向 `192.168.20.1`，静态地址应避开网关、已用地址及 DHCP 地址池（`.100–.249`）。原网段的维护主机 `192.168.30.8` 暂缓纳管。[站点配置](../sites/BitWebRouter/README.md)

在其中一台设备上勾选「由此设备自动登录校园网」。例如维护主机使用 `192.168.20.10`，另一台设备使用 `192.168.20.11`。网关在发现已登记的设备后分配一个共享 WAN，允许指定的主机访问配置中的校园网登录服务。该主机运行原有的自动登录程序，网关探测到认证成功后放行组内设备。保存另一台设备为登录设备可以转移职责。网关不保存校园网账号和密码。

全部维护设备离线满 10 分钟后回收 WAN，登记记录保留。同一维护 MAC 使用新地址时，网关通过当前 DHCP 租约或静态设备的 ARP 通告发起探测，再核对当前配对。更换了网卡时，移除原 MAC 并登记新 MAC。同一交换机上的维护设备与普通设备仍可在 LAN 内直接通信。

已有站点通过 APK 升级时保留现场 LAN 地址。若需从旧网段迁移，在控制台同步修改 OpenWrt LAN、DHCP 范围、终端静态设置及 Campus Gateway 的 `users`，再重新应用站点配置。

## LuCI 主题与语言

新镜像默认使用 Material 主题和简体中文。管理员可以在「系统 → 系统」的语言和界面设置中切换。使用已有 OpenWrt 25.12.6 的站点，也可以单独应用这两个设置。安装对应的官方软件包后，刷新 LuCI 页面即可生效。

```sh
apk update
apk add luci-theme-material luci-i18n-base-zh-cn luci-i18n-firewall-zh-cn luci-i18n-package-manager-zh-cn
uci set luci.main.lang='zh_cn'
uci set luci.main.mediaurlbase='/luci-static/material'
uci commit luci
```

Pro 和 Developer 镜像还预装了统计、流量监控、vnStat、LLDP、网络唤醒和 SQM 插件的中文包。

## 在个人 WAN 上启用分流

1. 在主设备上完成学校认证并打开用户门户，开启首页的「Clash 分流」。首次启用采用直连配置；有已保存配置的组继续使用原配置。
2. 点击顶部「Clash」进入 metacubexd。通过面板自带的远程配置操作输入 HTTPS URL，网关用本组出口获取并检查配置。支持节点订阅和包含节点、策略组、规则及 HTTP provider 的 Clash YAML，下载上限 1 MiB。节点订阅按原 URL 更新。
3. 在面板内查看连接或切换节点。关闭首页开关会恢复本组直连；下次启用时恢复配置和已保存的节点选择。

安装包内含 x86/64 Mihomo v1.19.34、metacubexd v1.278.1 静态文件及许可证。首次打包下载并校验固定摘要，离线构建可复用 `build/gateway/proxy/`。服务依赖 `kmod-tun` 和 `kmod-veth`。本地保留接口前缀 `cgt`、`cgp`，实例内部链路使用 `169.254.240.0/23`，分流路由表号为 `table_base + 128 + WAN 槽号`。每个用户的订阅凭据随私有 SQLite 保存，站点备份应按凭据管理。[Mihomo 对应源码](https://github.com/MetaCubeX/mihomo/tree/v1.19.34) · [metacubexd 对应源码](https://github.com/MetaCubeX/metacubexd/tree/v1.278.1)

## 回滚

先从控制台执行 `/etc/init.d/campus-gateway stop`。该操作撤销用户动态许可并回收运行资源，保留站点配置和 SQLite。若需要撤回站点配置，运行 `campus-gatewayd site --rollback`，再执行 `apk del luci-app-campus-gateway campus-gateway`。回滚会恢复首次应用前的 openNDS 配置。升级前复制完整数据目录或在停止服务后备份 SQLite；使用备份恢复绑定时，所有接入、租约和校园网状态仍会重新验证。ESXi 镜像回滚使用原 VM 的磁盘与网络配置，避免新旧 DHCP 同时接入同一网段。
