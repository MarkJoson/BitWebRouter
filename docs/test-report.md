# Campus Gateway 实验室验收记录

## 0.6.0-r1 个人门户、MAC 归组与出口保留

- 浏览器使用示例组数据验证桌面与手机布局、主机名、开关、重置确认框和原版 metacubexd 的远程配置表单。面板自动连接同源的本组控制接口。[桌面截图](images/portal-desktop.png) · [手机截图](images/portal-mobile.png)
- 隔离 OpenWrt 客户端通过 DHCP 上报 `fixture-a`，设备状态接口按 MAC 返回该名称。测试覆盖更换校园出口 MAC、其他组继续联网、静态维护设备换 IP，以及两个独立 WAN 从各自出口下载不同配置。
- Go 竞态测试使用可控时钟覆盖 10 分钟、30 天、空组被踢、组员活动续期与重启恢复。128 个槽位全部占用时，保留组仍占用原槽，新申请显示容量已满。30 天边界使用模拟时间验证。

现场已从 0.5.0-r5 升级至 0.6.0-r1。迁移前后的设备归属、出口身份与分流配置核对通过。临时客户端 `BitWebRouter-test` 在纯 IP 门户中显示正确，直接访问学校登录页得到 HTTP 200，未提交校园账号。验证结束时网关策略已就绪，IPv4 转发已开启。

## 0.5.0-r5 纯 IP 门户

在 OpenWrt 虚拟机中，测试客户端通过 DHCP 取得 `192.168.20.51`，将 DNS 指向没有解析服务的回环地址，并从 hosts 中移除门户域名。域名访问失败后，客户端通过 `http://192.168.20.1/portal` 取得纯 IP 跳转目标，读取门户、JS 和 CSS，建立会话并查到自身的 DHCP 地址。openNDS 的 HTTP 捕获响应指向同一 IP，并带有 FAS 参数。网关根地址仍引导到 LuCI 登录表单。

现场 ESXi 虚拟机已安装 r5。临时 LAN 客户端取得 `192.168.20.123`，先直接访问学校登录页并收到 HTTP 200。随后关闭测试客户端的域名解析，纯 IP 门户、会话和本设备状态 API 均通过验证。测试结束时，网关 IPv4 转发已开启，策略状态为就绪。

## 0.5.0-r4 DHCP 上线自动分配

- 单 LAN 的 OpenWrt 隔离测试中，三台取得 DHCP 租约的设备直接访问模拟学校登录页。两台只向学校提交测试凭据，随后通过不同的 WAN 地址上网，第三台继续等待认证。整个过程无需本地门户会话。
- 完整回归覆盖无浏览器设备纳管、IP/MAC 配对变更、维护组、共享 WAN、Clash 分流和后台进程重启恢复。[OpenWrt 验收脚本](../tests/vm-check.sh)
- 现场新 DHCP 客户端在首次访问本地门户前已打开 BITWEB 官方登录页，返回 HTTP 200。现场验收止于学校登录页，实际账号未参与。[现场记录](../sites/BitWebRouter/README.md)

## 0.5.0-r3 个人组登录与现场升级

- 网关单元测试覆盖两台在线成员同时取得登录入口、等待超过旧时限仍能访问、未验证时普通流量继续受限、成员配对变化及回收后旧检查 ID 失效。[个人组与登录测试](../gateway/service_test.go)
- 单 LAN OpenWrt 测试中，主设备和一个已纳管成员在两者均未提交凭据时分别从本组 WAN 读取模拟学校的登录表单，普通外网请求仍被拒绝。[组内两台终端的测试步骤](../tests/vm-check.sh)
- BitWebRouter 现场已安装核心和 LuCI 插件 `0.5.0-r3`。网关自检容量为 128，IPv4 转发开启。临时 LAN 客户端取得 DHCP 租约，打开本地门户，再经自己的 WAN 跟随学校跳转到 `http://10.0.0.55/srun_portal_pc`，收到 HTTP 200。测试在提交校园网账号之前结束。[现场配置](../sites/BitWebRouter/README.md)

## 0.5.0-r1 出口容量

- OpenWrt 隔离虚拟机按每批 4 个创建了 128 个 macvlan 出口。全部出口同时持有不同的模拟校园网 DHCP 租约。逐个用其源 IP 与 mark 验证策略路由，随后逐个回收。使用 `make test-gateway-capacity` 可复现。[128 个并发出口测试](../build/logs/bitweb-128-capacity.log)
- 128 个槽位的直连及代理标记、代理子网和路由表通过唯一性检查，第 129 个分配请求被拒绝。独立 Linux 网络命名空间成功提交了 128 组分流策略，并清空了所有转发许可。[容量和标记测试](../gateway/proxy_test.go) [内核策略测试](../gateway/policy_test.go)
- 使用 0.5.0 签名安装包的 OpenWrt 端到端回归通过，覆盖学校登录、两个独立 Mihomo 实例、成员恢复原组以及 openNDS 重启。真实校园网的并发租约配额和 128 个 Mihomo 同时运行时的吞吐、内存仍待现场测量。[模拟校园网端到端记录](../build/logs/bitweb-050-release-vm.log)

## 0.4.1-r1 个人组与 Clash 设置恢复

- 可控时钟测试模拟全组离线 600 秒，随后重建服务，仅让两台成员回到 LAN。首台成员恢复原组的 WAN MAC 和启用的配置，第二台看到认证进行中。首台离线后，第二台可以接手，旧尝试失效。成员 IP 改变后须重新纳管。[个人组恢复测试](../gateway/service_test.go)
- 从含旧配置的 SQLite schema 3 升级后，原配置和启用状态保留。测试覆盖关闭再启用分流、替换和删除配置、订阅移除已选节点，以及控制接口暂时失败时等待重试。[Clash 配置测试](../gateway/proxy_test.go)
- 在模拟校园网中，主设备 A 的 WAN 释放后，断开 A 的交换机接线，仅用一台成员在官方登录页完成认证。成员经 A 的订阅代理联网，A 回来后共用同一出口。另一个组在槽位被其他设备复用后仍恢复其面板选择的 `REJECT`，实际业务请求被拒绝。[最终镜像端到端记录](../build/logs/group-memory-release.log)
- 最终 VMDK 通过 UEFI 启动。核心和 LuCI 插件均为 0.4.1-r1，工厂镜像的服务初始停用。[工厂启动记录](../build/logs/group-memory-factory.log)

## 0.4.0-r1 维护设备共享出口

- 新镜像的 LAN 网关为 `192.168.30.2/24`。在同一交换机上模拟关闭 DHCP 的原路由器 `192.168.30.1`，静态设备可以访问原路由器，并通过 CampusWrt 的独立维护 WAN 上网。[单 LAN 测试记录](../build/logs/maintenance-final-vm.log)
- Chrome 在中文 LuCI 中按 IP 登记 `192.168.30.10` 和 `192.168.30.11`，选择第一台负责自动登录，页面列出了探测到的 MAC、在线状态及各自用途。[维护设备界面](../build/preview/luci-maintenance.png)
- 另一次运行关闭了测试 LAN 的 DHCP，移走租约文件并等待转发许可过期。登录设备随后使用静态地址完成认证，两台维护设备访问 HTTPS 检测服务均显示同一个校园网源地址。[关闭 DHCP 后的联网记录](../build/logs/maintenance-static-only.log)
- 只读管理员写入时收到拒绝。认证前只有指定设备可以访问校园网登录服务；认证成功后，两台静态设备在模拟校园网显示相同的源地址，且与普通用户的 WAN 不同。更换成员 MAC 后记录失效，恢复原 MAC 后须管理员重新确认。[共享出口与撤权测试](../build/logs/maintenance-final-vm.log)
- 单元测试覆盖登录设备切换、数据库重开后保留失效记录、离线宽限期满十分钟回收，以及网关、广播、网络和网段外地址校验。[维护组测试](../gateway/maintenance_test.go)
- 重载 fw4 并终止 openNDS 后，控制器恢复认证服务，普通设备重新取得原出口。测试同时验证了站点回滚及卸载。[端到端回归](../build/logs/maintenance-final-vm.log)

## 0.3.0-r2 LuCI 主题与简体中文

在 OpenWrt 25.12.6 虚拟机上，Chrome 请求英文页面时，登录页仍显示中文并加载 Material 样式。登录后在「服务 → 校园网关」看到三个在线设备和一个已分配的出口，点击「断开整个出口」后，页面显示「当前没有已分配的出口」。[实际界面](../build/preview/luci-material-zh-cn.png)

## 0.3.0-r1 个人 WAN 分流

- 在 OpenWrt 25.12.6 x86/64 虚拟机里，两个已认证 WAN 各自拉取不同的 HTTPS 订阅。模拟校园网记录到两个不同的订阅下载源地址。两个面板列出的节点互相独立，A 的纳管设备使用 A 的代理节点，成员打开控制接口或修改分流设置时收到拒绝。[单 LAN 分流记录](../build/logs/proxy-release-vm.log)
- B 导入带选择组的 YAML，选择 DIRECT 后在 TCP、UDP 测试服务上均显示 B 的校园网地址。用面板 API 将 B 切到 REJECT 后 B 的请求失败，A 继续通过代理节点连接。主动杀掉 A 的 Mihomo 后，A 和成员的业务连接均失败，重启后恢复代理出口。上游认证失效后重新登录的测试使用同一条 WAN。[故障与重认证记录](../build/logs/proxy-release-vm.log)
- 释放 B 的 WAN 后，已打开的面板 WebSocket 随即关闭。另一台设备重用该槽位时默认直连，无法访问原面板。B 再次连接时恢复自己保存的分流设置。[出口回收与复用记录](../build/logs/proxy-lifecycle-vm.log)
- Chrome 从真实用户门户导入 YAML、启用分流并打开本地 metacubexd，实际页面显示该配置中名为 `browser-group` 的选择组。[浏览器截图](../build/preview/wan-proxy-dashboard.png)
- 同时启用两个实例时，其中一个进程的有效 UID 为 65534，Linux 有效 capabilities 为零，单次读取 VmRSS 为 44,776 KiB。该数值对应实验配置和当时的连接数，现场并发容量仍需根据硬件和实际订阅测量。
- Go 竞态测试、`go vet`、隔离网络命名空间的 nftables 测试通过。两个 APK 的签名、校验清单及镜像包锁摘要均已核对。最终 VMDK 通过 UEFI 启动，两个 0.3.0-r1 包已预装，服务初始停用。[工厂启动记录](../build/logs/proxy-factory.log)

## 0.2.0-r1 LuCI 插件

OpenWrt 25.12.6 x86/64 实验镜像和签名安装包在本地 QEMU 中验证，WAN 接模拟校园网，LAN 接普通软件交换机。

- Chrome 使用 OpenWrt 管理员账号登录「服务 → Campus Gateway」。页面显示三个在线设备和一个已分配的 WAN。点击“断开整个出口”后，设备出口表刷新为空。[实际界面](../build/preview/luci-campus-gateway.png)
- 通过 HTTPS 调用 rpcd，匿名读取状态和只读账号断开出口均返回拒绝访问。只读账号和管理员可以读取状态。控制器管理 socket 权限为 root 专用。旧的独立管理页和监听端口已关闭。[单 LAN 测试记录](../build/logs/gateway-luci-vm.log)
- 核心服务与 LuCI 插件的 APK 均通过签名验证及 SHA256 校验，两份摘要与实验镜像 `packages.lock` 中的记录一致。核心服务的 Go 测试通过竞态检查。
- 最终 VMDK 通过 UEFI 启动测试。核心服务和插件均为 0.2.0-r1。默认停用时，rpcd 返回 `SERVICE_DISABLED`，LuCI 仍可显示服务状态。[工厂镜像测试记录](../build/logs/gateway-luci-factory.log)

单 LAN 端到端测试还覆盖用户门户独立登录、自助共享、IP–MAC 配对失效、openNDS 重启和 fw4 重载。停服后 LuCI 查询返回控制器不可用，站点回滚和卸载两个包均通过。验证环境使用模拟校园网。

## 0.1.1-r1 单 LAN（历史版本）

OpenWrt 的 WAN 接模拟校园网，LAN 单独连接另一网络命名空间内的普通软件交换机。手机、电脑和无浏览器终端使用同一 DHCP 服务。测试分别使用普通以太网设备和 OpenWrt 上仅接一条下行链路的 LAN 桥。测试命令为 `make test-gateway-vm` 和 `CAMPUS_BRIDGED_LAN=1 make test-gateway-vm`。

- 发布 VMDK 的 UEFI 启动、预装包版本和默认停用检查通过。镜像包锁中的 APK 摘要与独立安装包一致。[工厂启动记录](../build/logs/gateway-flat-factory.log)
- 同一 LAN 上的管理密码登录成功，匿名请求和普通设备会话无法读取管理状态。两个设备各自登录后获得不同校园网出口。无浏览器设备直接纳管，已有独立 WAN 的设备确认后切换。[发布包端到端测试](../build/logs/gateway-single-lan-final.log)
- 拔掉主设备的交换机接线后，网关 LAN 仍连通，成员继续使用原 WAN。主设备重连后恢复同一出口。更改成员的 DHCP 地址或保留 IP 更换实际 MAC 均会使原绑定失效，恢复旧配对后仍需重新纳管。[共享 LAN 桥测试](../build/logs/gateway-single-lan-release.log)
- 控制器暂停时转发许可到期，fw4 重载、openNDS 独立重启后恢复原出口，路由丢失时禁止回退。停服、站点回滚、内核表清理及卸载通过。
- 同一 OpenWrt 测试环境内完成 100 次动态 WAN 创建、DHCP 分配、策略路由安装与资源回收，耗时约 310 秒。[压力测试串口记录](../build/logs/gateway-flat-stress.log)
- 单元测试覆盖旧 SQLite 绑定和设备归属在共享 LAN 上的恢复，换 IP 的设备须重新纳管。单元测试使用可控时钟验证最后一个在线成员离开、600 秒回收边界和宽限期内重连。局域网探活与出口转发分别验证。

真实校园网、ESXi 及物理交换机的验收尚未进行。

## 0.1.0-r1 历史实验

以下均为旧版 QEMU 实验。设备 A、B 和哑终端分别连到不同的虚拟桥端口，另设维护出口和管理测试地址。模拟校园网按源地址记录登录、探测、DNS 和外网请求。固件为 OpenWrt 25.12.6 x86/64 Developer，内核 6.12.112，openNDS 10.3.1-r3。

下表用例编号与日志均对应旧版测试定义。

### 构建与测试入口

```sh
make test-gateway
make test-gateway-kernel
make gateway-image OFFLINE=1
make test-gateway-vm
make test-gateway-stress
```

`test-gateway-kernel` 需要系统允许非特权用户命名空间及 nftables。VM 在临时 QCOW2 上运行，不改写发布镜像。通过 `CAMPUS_TEST_LOG` 可指定串口日志路径，默认 `build/logs/gateway-smoke.log`。

发布镜像通过 UEFI 首次启动测试。端到端测试使用相同版本的 OpenWrt 系统和发布 APK，并通过服务停止、回滚和卸载验证。见[首次启动串口记录](../build/logs/gateway-current-boot.log)及[端到端串口记录](../build/logs/gateway-release-validation.log)。

### 旧版分项记录

| 范围 | 证据 |
| --- | --- |
| 工件 | APK 签名与索引验证，以及镜像校验清单。Developer 实验镜像在隔离 QEMU 中完成 UEFI 启动和默认停用状态检查。 |
| 设备归属 | Go 测试验证默认出口独立，直接纳管，目标确认，IP 或 MAC 配对变化撤权，纳管请求作用域和 CSRF。 |
| 生命周期 | Go 测试用模拟时钟验证 600 秒边界、在线无流量设备保留出口、宽限期重连及 100 次控制面分配回收。 |
| 内核规则 | 隔离主机命名空间实际安装并替换超时集合、桥源地址校验、双向策略路由门控和 NAT 规则。 |
| 校园网与硬件 | 真实 ESXi、校园网和物理 AP 没有接入本实验。SSO、生产可信身份、硬件二层转发、真实会话注销和性能留待现场验证。 |

### 旧版规格用例追踪

控制器、设备门户、APK 和实验镜像为 `implemented`。下表中的通过证据标为 `tested-in-lab`。真实校园网和物理接入验收为 `blocked`，待提供相应环境。当前无 `tested-on-campus` 条目。

设备门户以当前设备接入身份为作用域，原 T09 的成员邀请改为目标设备确认。本表的「部分」表示已完成所列验证，仍有未覆盖的故障方式或现场条件。

| 用例 | 覆盖 |
| --- | --- |
| T01–T04 | VM 中固定维护源地址、未绑定设备阻断、两个独立 MAC/IP、个人组认证期间仅批准的登录目标可访问，当前同组有效成员的行为见 0.5.0-r3 记录。 |
| T05–T07 | VM 中从客户端直接向 mock 官方页面提交凭证，两个终端同组共用一个 WAN，哑终端通过可信接入纳管。 |
| T08–T10 | 认证前门控与纳管授权条件的单元测试，针对目标设备的确认、重放拒绝、作用域隔离与跨组抢占拒绝。 |
| T11–T13 | 换 IP 后撤销旧配对的 VM 用例，移除时先收紧转发许可的单元测试，以及主设备离线、有效成员保留 WAN、10 分钟边界与重连测试。 |
| T14 | VM 中让 mock 上游撤销 A 的认证，验证 B 仍可访问，并通过官方页面恢复 A。 |
| T15–T18 | VM 用例覆盖路由表消失、停止门控续期和 fw4 重载，并确认 openNDS 单独重启后控制器继续运行，设备恢复原 WAN。部分。WAN 端 DHCP 边缘情况和持续 UDP 流仍需验证。 |
| T19 | 固件默认停用的 UEFI 启动、SQLite 归属写入与读取。部分。需验证整机掉电后重新接线和上游认证恢复。 |
| T20 | VM 从所属 WAN 代理 DNS，固件内核禁用 nft flow offload。部分。物理硬件转发和实际 IPv6 接入另行验收。 |
| T21–T22 | 单元测试覆盖并发容量、认证过期释放资源、旧探测结果及资源代次。 |
| T23–T24 | VM 验证用户桥不同端口之间的二层阻断、独立管理网登录及用户网无法访问管理端口。单元测试验证设备会话与 CSRF。同一 LAN 上的管理员权限须在新版复测。 |
| T25 | 通用 Provider 明确返回上游注销不支持，运行测试覆盖本地租约和路由资源清理。 |
| T26 | VM 验证 HTTP 捕获、HTTPS FAS、直接官方页面请求和同 WAN 探测。真实学校的 SSO、验证码、重定向与会话接口待现场配置。 |
| T27 | 控制面 100 次循环通过。同版 VM 完成 100 次实际 macvlan、DHCP、策略路由安装和回收，耗时约 302 秒。每次检查保留路由规则、接口和租约文件是否已清理。[压力测试串口记录](../build/logs/gateway-wan-stress.log) |
