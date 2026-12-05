# Campus Gateway：产品需求与技术实施规范

- 文档版本：v1.0（实施基线）
- 目标平台：OpenWrt，采用 firewall4/nftables 的版本；具体发行版、硬件架构及 openNDS 包版本由部署前探测确定并锁定。
- 产品定位：多租户、自服务校园网认证网关。
- 文档用途：作为 Codex 的实现约束、任务分解和验收依据。本文中的 MUST / 必须 为强制约束；建议参数为可配置初始默认值，不代表已测量性能。

现场使用一个 WAN 和一个 LAN。LAN 连接普通交换机，设备共用同一 IPv4 子网。单 LAN 版本的发布状态见[测试报告](docs/test-report.md)。

## 0. 给 Codex 的执行指令

以本文件为需求基线，在现有仓库上实现 Campus Gateway。先检查已有代码、OpenWrt 版本、内核能力、物理网卡和 LAN、WAN 接线、openNDS 实际安装版本与配置，再形成最小实施路径。不得擅自将多租户固定出口改成多 WAN 负载均衡，不得使用普通用户校园网密码作为系统输入，不得将 MAC 单独视为可信身份，不得以模拟测试代替真实校园网验证。

按第 8 节的阶段顺序实现。每阶段提供可执行测试、可复现配置、失败回滚方法和阶段验收报告。若仓库已有合适组件则复用；避免重复实现 DHCP、Captive Portal、NAT 等成熟基础设施。涉及目标路由器防火墙和管理接口的修改，先进行离线验证和可恢复部署，不得默认改动真实设备的上联或现有 LAN。

遇到无法确认的校园网协议细节，将其隔离在 CampusProvider 适配器和部署配置中，使用 mock upstream 完成通用部分；不得编造 Portal URL、状态查询接口或假设能够读取校园网账号。交付时逐项标记 implemented / tested-in-lab / tested-on-campus / blocked。

## 1. 产品定义与范围

### 1.1 已知环境与前提

已由需求方确认：校园网允许一个物理以太网接入端口下存在多个 MAC，并允许不同 MAC/IP 独立完成校园网认证；只需避免 IP 与 MAC 冲突。校园网对常规 NAT 流量没有较多限制。仍须确认实际认证页面的重定向机制、认证有效期、状态检测方法、HTTPS 和必要域名、会话注销方式及实际接入政策。

校园网认证身份为独立的上游网络会话，不假设校园网暴露账号标识或 OAuth/SSO 身份。用户只使用有权使用的校园网账号；系统不规避校园网账号限制或访问控制，不以 MAC 冒用他人身份。

### 1.2 产品目标

OpenWrt 在校园网上联按需创建逻辑 WAN。设备通过 DHCP 上线后自动领取或复用出口，直接登录校园网，也可以由用户将其他设备纳入本机所属的 WAN。

主要目标：

1. 设备各自拥有逻辑 WAN，管理员从同一 LAN 登录 LuCI。
2. 所有普通用户通过自己的校园网认证会话上网，系统不收集或保存普通用户校园网凭证。
3. 用户自主管理个人网络及成员设备；归属关系可持久化，出口资源动态分配、回收。
4. Wi-Fi 与以太网均支持接入；未认领终端可以被发现，但不能直接访问互联网。
5. 认证、路由、NAT、DNS、连接回收保持一致，任一控制环节异常时普通用户流量默认阻断。
6. 用户无需访问 LuCI 或 SSH 即可完成日常操作；管理员在同一 LAN 登录 LuCI。

### 1.3 非目标（v1）

不实现多 WAN 负载均衡、跨用户出口故障转移、校园网密码代理、HTTPS 中间人、校园网账号自动识别、校园网计费查询、多路由器集群、互联网入站端口映射、复杂 QoS、IPv6 用户出口。保留扩展点，但不得为了这些功能预建复杂框架。用户可以查看本地统计，但该统计不是校方账单。

### 1.4 角色与权限

| 角色 | 操作范围 |
| --- | --- |
| 普通设备 | 从自己的门户登录校园网、按 IP 或 MAC 纳管设备、解除绑定 |
| 共享成员 | 使用所属 WAN，确认切换或退出共享 |
| 管理员 | 在 LAN 上通过单独的管理员会话查看网关状态、执行运维操作 |

## 2. 网络拓扑与总体设计

```mermaid
flowchart LR
    Campus[校园网] --- WAN[OpenWrt 物理 WAN]
    WAN --- LAN[OpenWrt LAN]
    LAN --- Switch[普通交换机]
    Switch --- A[手机或电脑]
    Switch --- B[其他终端]
    Switch --- Printer[打印机]
```

每个逻辑 WAN 在同一物理上联上独立获取校园网地址。下文的 Owner 指创建个人组的主设备，Group 指共用其 WAN 的设备集合。设备全部通过同一 LAN 接入，网关用 MAC 区分设备，用当前 IP–MAC 配对确定转发归属。交换机内部的设备互访可直接完成。

### 2.1 组件职责

| 组件 | 职责 |
|---|---|
| OpenWrt netifd / fw4 | 基础网络、WAN 和 LAN、防火墙基线、生命周期事件 |
| openNDS | 用户桥 Captive Portal 捕获、FAS 交互、客户端认证状态、主动授权和注销 |
| campus-gatewayd | 唯一控制面：Owner/Group/Device、WAN 生命周期、策略安装、状态验证、异常恢复 |
| Portal Web | FAS 页面、个人网络管理、设备绑定 |
| LuCI 插件 | 服务 → 校园网关，使用 OpenWrt 会话和 rpcd 权限查看状态、断开出口 |
| 维护设备 | 管理员按静态 IP–MAC 配对登记，指定一台设备自动登录；同组共享一个维护 WAN |
| CampusProvider | 校园网 Portal 发现、允许访问的目标、会话状态探测、可选注销 |
| DNS Gateway | 按客户端归属处理 DNS，提供用户门户域名与受限认证解析 |
| Linux macvlan / DHCP / RPDB / nftables | 数据面、上游独立 MAC/IP、独立路由表、NAT 和阻断 |

控制面只修改本产品拥有的资源，不接管系统全部路由和防火墙。默认直连的数据面在内核转发。启用个人 WAN 分流后，本组 TCP/UDP 流量进入该实例的 TUN，具体权限和路由见第 6.5 节。

## 3. 产品行为定义

### 3.1 首次连接与会话恢复

设备取得 DHCP 地址且网关通过 ARP 确认配对后，后台自动为该组创建或复用逻辑 WAN。客户端可直接打开学校登录页，也可通过系统联网提示进入。个人组的在线有效成员均可同时通过本组 WAN 访问已批准的官方页面和依赖。校园网凭据由浏览器直接提交给学校。网关通过同一 WAN 验证上游状态，再为符合条件的在线成员开放转发。重复打开门户复用已有归属和有效会话。认证过期时提示在官方页面重新登录。

### 3.2 自助纳管

在自己的门户输入在线目标的 IP 或 MAC。网关核对当前配对。目标尚无独立 WAN，或只有后台自动分配、尚未认证且没有个人配置的独立 WAN 时，可以直接纳管。目标正在使用独立 WAN 或保有个人配置时，由目标在自己的门户确认切换；若已被其他设备纳管，须先解除原绑定。同一 MAC 更换 IP 时撤销旧许可和相关连接，确认新地址后自动恢复共享。接手旧 IP 的其他 MAC 按其自身归属处理。设备列表、操作权限和会话范围均由服务端核验。
### 3.3 主动注销、认证失败、设备离线

| 事件 | 强制行为 |
|---|---|
| 移除单个设备 | 先关闭该设备转发门控，撤销 openNDS 授权，清除其旧连接；不影响其他成员 |
| Owner 断开本地 Wi-Fi | 若其他成员仍在线，保持 Group WAN；不因 Owner 离线强制断网 |
| 全部成员确认离线 | 进入 IDLE，启动可配置回收计时；期间重新接入且会话有效则恢复 ACTIVE |
| 设备无业务流量但仍在线 | 保留该组的 WAN |
| 上游认证明确失效 | 立即关闭整个 Group 的一般外网，保留绑定，个人组内任一有效设备可发起重新认证 |
| 校园网上联故障或探测不确定 | 记录 DEGRADED/UNKNOWN，按阈值进入阻断；不回退其他 WAN |
| 主动断开校园网 | 阻断全组、撤销授权、按支持情况注销上游、释放 WAN；保留个人网络与设备 |
| 解除纳管 | 撤销成员许可和对应绑定，其他成员继续使用原 WAN |
| DHCP IP 变化或冲突 | 阻断旧出口，清理相关连接、更新路由和 NAT、重新检测认证，不假设旧认证仍有效 |
| openNDS/守护进程/防火墙重启 | 默认拒绝普通用户外网；重建并核验全部必要条件后逐组恢复 |
| WAN 达到资源上限 | 拒绝新分配并显示原因；允许回收明确闲置会话，不强制踢掉活动 Group |

### 3.4 界面要求

| 页面 | 主要内容与操作 |
|---|---|
| `/portal` | 当前设备状态、打开官方登录页、检查认证、按 IP 或 MAC 纳管、确认切换、退出共享 |
| LuCI → 服务 → 校园网关 | 网关运行状态、设备出口和断开操作 |

BitWebRouter 的用户可从 LAN 打开 `http://192.168.20.1/portal`。手动入口、HTTP 捕获跳转和门户 API 均支持直接使用网关 IP，客户端可使用自定义 DNS。网关根地址提供 LuCI。

设备识别、授权决策和状态均由服务端控制，不信任前端传入的 Owner/Group ID、MAC 或 IP。错误信息应具体且可操作，如“校园网 DHCP 获取失败”“校园网认证尚未完成”“该设备已属于其他网络”“出口容量已满”，避免笼统的登录失败。

## 4. 领域模型、状态机与资源生命周期

### 4.1 数据对象

| 对象 | 关键字段 | 持久化 |
|---|---|---|
| NetworkGroup | 主设备 MAC、逻辑 WAN 标识、当前状态 | 归属可持久化，上游状态重验 |
| Device | 当前 MAC、LAN IP、最后观测、在线状态 | 在线观测为运行时 |
| DeviceBinding | 主设备 MAC、成员 MAC、最近确认的 IP、有效性 | 是 |
| ClaimRequest | 发起设备、目标 IP 和 MAC、到期时间 | 等待目标确认期间有效 |
| WANSession | `id`, `group_id`, `ifname`, `ifindex`, `mac`, `ipv4`, `prefix`, `gateway`, `dns`, `lease_expires`, `table_id`, `route_mark`, `state`, `generation` | 运行时；可保存非权威诊断快照 |
| 认证状态检查 | WAN 实例范围的检查 ID、状态、官方登录 URL | 随该 WAN 回收而失效 |
| AuditEvent | `timestamp`, `actor_id`, `action`, `target_id`, `result`, `reason` | 有限保留；敏感数据脱敏 |

约束：一个启用绑定的设备最多属于一个 Group；一个 Group 最多一个有效 WANSession；WAN MAC/IP/table/mark 在活动会话内唯一；所有权、设备绑定、WAN generation 及外网许可分开维护。使用 SQLite 保存持久配置及审计（事务、唯一索引、schema migration）；运行时 kernel/nft/DHCP 状态不可直接由旧 DB 快照当成已生效。普通用户校园网凭证不得进入数据库、日志、请求体或遥测。WAN MAC 可保存为稳定随机的本地管理单播地址，不复制校园网其他真实设备 MAC。

### 4.2 分离状态机

避免一个巨大的 SessionState 同时描述设备、WAN、上游认证和组生命周期。

- DeviceBinding：UNBOUND / CLAIM_PENDING / BOUND / REVOKED。
- DevicePresence：ONLINE / OFFLINE / UNKNOWN；无流量不等价于 OFFLINE。
- WANResource：ABSENT / ALLOCATING / READY / RELEASING / ERROR。
- UpstreamAuth：UNKNOWN / REQUIRED / CHECKING / VERIFIED / DEGRADED。
- Group 对外状态：DISCONNECTED / ALLOCATING / AUTH_REQUIRED / ACTIVE / IDLE / DEGRADED / ERROR（由前述状态派生）。
- 同组成员查询同一 WAN 的认证状态，重新分配 WAN 时更新检查 ID。

```mermaid
stateDiagram-v2
    [*] --> DISCONNECTED
    DISCONNECTED --> ALLOCATING: 主设备或有效成员请求连接
    ALLOCATING --> AUTH_REQUIRED: DHCP 成功，待认证
    ALLOCATING --> ERROR: 分配失败
    AUTH_REQUIRED --> ACTIVE: 校园网验证且门控完成
    AUTH_REQUIRED --> DISCONNECTED: 取消或超时并回收
    ACTIVE --> IDLE: 所有成员确认离线
    IDLE --> ACTIVE: 成员重新接入且验证通过
    IDLE --> DISCONNECTED: 回收期限到达
    ACTIVE --> AUTH_REQUIRED: 认证明确失效
    ACTIVE --> DEGRADED: 上游或探测异常
    DEGRADED --> ACTIVE: 重新验证通过
    DEGRADED --> AUTH_REQUIRED: 明确失效
    ACTIVE --> DISCONNECTED: 主动断开并回收
    AUTH_REQUIRED --> DISCONNECTED: 主动断开
    ERROR --> DISCONNECTED: 回滚完成
```

个人组等待认证时，所有在线且配对有效的成员均可访问批准的登录服务，直到组状态或成员资格变化。重复点击复用同一 WAN。维护组由管理员指定的设备登录。过期回调/探测结果必须校验 WAN generation，避免对已经回收并复用的 WAN 执行放行。

### 4.3 WAN 分配/回收

`AllocateWAN(groupID)` 以 Group 为并发锁或单工作队列，幂等执行：预留资源 ID → 安装拒绝门控 → 创建 Macvlan → 启动 DHCP → 验证租约及唯一性 → 安装独立 RPDB/路由表/NAT → 建立受限认证访问 → 允许认证尝试。任一步失败按逆序清理，保留可诊断错误。

`ReleaseWAN(groupID, generation)`：原子撤销 ACTIVE/认证访问 → 撤销组成员 NDS 授权 → 精确删除相关 conntrack → 尽力执行校方支持的注销（仅在该 WAN 仍可用时）→ 停止 DHCP/按支持方式释放租约 → 删除接口、路由、标记、动态集合项 → 回收 ID。不得因为上游不支持 logout 就永久占用本地资源；没有注销接口时说明上游会话可能等待自然超时。

默认在最后一个有效成员确认离线后开始 600 秒计时。组主可将保留策略改为 30 天。组内设备在线且出口联网验证成功时刷新截止时间；空组继续续租和探测，直到期限届满或学校明确要求重新认证。期间有有效成员返回即取消回收。结合按设备的邻居探测判断在线状态，避免将共享 LAN 的链路状态、零流量或租约到期单独当作离线证据。

### 4.4 建议初始参数（可由配置覆盖）

| 配置 | 初始建议 |
|---|---|
| `max_active_user_wans` | 128（按需创建） |
| `max_pending_auth` | 4（正在申请地址或首次检查的 WAN） |
| `max_devices_per_group` | 16 |
| `dhcp_acquire_timeout` | 20 s，有限重试 |
| `wan_idle_grace` | 600 s |
| `auth_probe_interval` | 30 s，可带抖动 |
| `auth_unknown_threshold` | 3 次连续不确定后阻断；明确失效立即阻断 |
| `gate_lease_ttl` | 15 s；守护进程每 5 s 续期，崩溃后最长 15 s 内停止普通用户外网 |
| `claim_ttl` | 600 s，目标设备确认的有效期 |
| `owner_session_ttl` | 12 h，另设空闲超时 |
| `user_ipv6` / `flow_offload` | false / false |

参数是初始工程选择，不是已确认的最优值。授权容量应同时考虑活动、待认证和 IDLE 尚未回收 WAN。设置资源上限、并发准备上限、全局速率限制和申请超时，避免未认证设备耗尽 DHCP 地址与虚拟接口。

## 5. 技术设计及安全不变量

### 5.1 动态 WAN：Macvlan + DHCP

物理上联由 netifd 管理；普通用户 cwan* 由 campus-gatewayd 唯一管理。v1 推荐 Linux Netlink（或经参数校验的 `ip` 命令）创建 macvlan，配合独立 `udhcpc` 实例和自定义 DHCP hook。普通 WAN 默认 macvlan `private` 模式，实际验证物理/DSA 上联与驱动支持；不得为普通用户动态改写 netifd 的基础 UCI，不得因每次认证重启整个网络。

示例（仅说明机制，不是可直接执行的生产脚本）：

```sh
ip link add link "$UPLINK" name cwan001 address "$UNIQUE_MAC" type macvlan mode private
ip link set dev cwan001 up
# 独立 udhcpc -i cwan001，使用产品自有 hook，禁止默认脚本修改 main 路由和全局 resolv.conf
```

DHCP hook 只报告租约事件给守护进程；按接口、WAN generation 验证事件，防止过期回调。地址配置避免为普通 WAN 在 main 表生成竞争的同网段 connected/default 路由（如使用 `noprefixroute` 并显式配置所属路由表，目标环境验证）。检查网段重叠、已有 WAN IP、MAC 重复、实际 ARP 冲突；若检测异常拒绝激活。根据现场需要配置局部 loose rp_filter 或等效回程策略、ARP ignore/announce 等，避免同子网多个 WAN 的 ARP flux；不得全局无条件放宽安全设置。验证同一上游网关从多个 cwan 接口均可独立 ARP、DHCP、通信。

### 5.2 策略路由、NAT 与转发门控

每个 WAN 独立 routing table、mark、上游 IP 和 NAT 出口。mark 掩码必须避开 openNDS 和其他实际运行组件的标记位。openNDS 当前文档所列默认 authenticated mark 为 0x30000，不能直接用完整赋值覆盖其位。当前实现用高 8 位标识第 1 至 128 个出口，另用第 23 位（`0x00800000`）标识发往 Clash 的流量。路由匹配掩码为 `0xff800000`，部署时检查冲突。

```text
LAN ingress identity + observed MAC + assigned IPv4
    -> anti-spoof / binding validation
    -> device-to-group / group-to-wan lookup
    -> set only CampusGateway-owned mark bits
    -> RPDB lookup group routing table
    -> forward gate: identity + membership + state + expected oif
    -> openNDS and fw4 checks
    -> SNAT/MASQUERADE on correct cwan only
    -> campus network
```

- nftables 使用动态 map/set 维护有效源身份、Group/WAN mark、预认证设备、允许出口、当前 ACTIVE 许可和认证 allowlist。状态更新尽量通过原子 nft transaction，不为每个数据包调用守护进程。
- Policy routing：为每个 WAN 安装上游直连、网关、所需本地路由及 default；为专属 mark 安装 `lookup table`，紧接匹配同一 mark 的 `unreachable` 或等效终止规则，防止 table miss 回退 main 默认路由。预留明确的规则优先级；不要覆盖其他业务 RPDB。入口尚无归属时禁止普通用户外网，即使 main 有可用默认路由。
- 路由器本机发出的校园网状态探测、DNS 转发、注销请求，使用与目标 WAN 一致的 SO_MARK、SO_BINDTODEVICE、源地址与 RPDB 组合（按实现需要选择并测试）；必须走所属 WAN。入站回包依赖正确的 conntrack 逆 NAT、本地路由以及 WAN 归属验证；不得对所有入站回包盲目恢复导致其错误回流上游的 mark。
- NAT 仅在经过合格转发检查并匹配所属 cwan 时启用；严禁对用户桥设置无条件向物理上联的 masquerade 或 forwarding。默认拒绝外部主动入站。
- 每个包（含 ESTABLISHED/RELATED）均需通过独立的撤权门控，不能仅凭旧 conntrack 状态继续访问外网；规则安装顺序保证撤权先于资源释放。变更归属/IP/WAN 时，按受影响设备或 WAN 精确清除旧 conntrack；不使用全局 conntrack flush。资源 ID 仅在规则及残余连接清理后复用。
- 配置静态拒绝基线，保证即使守护进程未启动、动态表不存在或 fw4 reload 失败，普通用户也不会经任意默认 WAN 转发。动态允许规则与实际 fw4/openNDS 链兼容；使用独立的产品 nftables 表/受支持的 fw4 include，验证 chain hook/priority、accept/drop 和 flowtable 行为。独立 base chain 的 accept 不能覆盖其他 base chain 的 drop。
- 关闭用户网络 software/hardware flow offloading（含可能绕开 bridge/nft 检查的硬件转发），直至验证撤权、计数、策略和隔离不被旁路。
- 用户网络 v1 仅 IPv4：禁止用户 IPv6 外网转发和 WAN IPv6 旁路，关闭该用户网段 RA/DHCPv6。

外网授权判定（逻辑，不是可直接复制为 nft 语法）：

```text
CanForward(device, packet) =
  CurrentVerifiedBinding(device)
  AND PacketMatchesCurrentAccessIdentityAndIP(device, packet)
  AND GroupEnabled(device.group)
  AND CurrentWANGenerationReady(device.group)
  AND DestinationInterface == AssignedWAN(device.group)
  AND LiveGateLease(device.group)
  AND (
       (UpstreamAuthVerified AND NDSAuthenticated AND ActivePolicy)
       OR
       (EligibleOnlineGroupMember AND ApprovedAuthDestination AND AuthStagePolicy)
      )
```

本地 DHCP、Portal、必要 DNS 及经授权的局域网通信不视为一般外网访问。预认证分支仅允许组内有效成员访问批准的认证目标。实现时分别验证 `openNDS`、产品门控和 fw4 均允许相应流量。守护进程失去心跳时动态许可通过 nft timeout 或经验证的独立 watchdog 失效，静态拒绝保持有效。

### 5.3 openNDS 与官方 Portal 集成

openNDS 使用现场 LAN 设备。采用 FAS（Forwarding Authentication Service）作为本地入口；按所锁定包版本配置 gatewayinterface、FAS URL/port、安全级别和密钥、允许用户访问本地服务、预认证 Walled Garden、preemptive auth。不得修改 openNDS 核心源码；升级安全的 custombinauth hook 用于通知事件，`ndsctl json/status` 用于状态对账。若版本有 `auto_run` 等必要选项，显式配置。实际配置以该版本官方文档及设备实测为准。

原生 Portal 流程的关键：从组 WAN 发现或配置官方登录 URL，先准备组内有效成员的受限路径，再将其跳转到官方域名。openNDS Walled Garden 和产品每设备门控同时生效，不能将整个上游网段、任意 TCP/443 或任意公网地址加入放行列表来解决兼容性。若官方 Portal 依赖 HTTP/80、动态 FQDN、SSO/CDN、验证码等，逐项验证 openNDS 对目标的放行、HTTP 捕获规则及 DNS/IP 动态更新；不能假设任意 HTTP 跳转都能穿透。若校园网必须使用本机真实 LAN MAC、特殊非浏览器协议，或认证链无法在可接受的访问范围内直接通过，则标记 Provider 不支持模式 A 并阻断该功能，不退化为收集密码或关闭 TLS 校验。

授权示例：`ndsctl auth <client-IP-or-MAC>` 和 `ndsctl deauth <client-IP-or-MAC>`；对已连接的哑终端启用 `allow_preemptive_authentication`，先验证接入及 IP 归属再授权。禁止使用 `trustedmac` 绕过产品会话门控。BinAuth 的认证/注销事件仅作为通知，不作为上游认证真值。NDS 自身超时或重启自动恢复后，重新对账并按 Group 权限处理，不允许 stale NDS 状态独立提供外网。采用 Unix socket/受限命令调用，避免 shell 拼接用户输入。

### 5.4 CampusProvider：认证与探测

定义最小接口，不要求实现未知校方协议：

```go
type CampusProvider interface {
    DiscoverPortal(ctx context.Context, wan WANContext) (PortalInfo, error)
    Probe(ctx context.Context, wan WANContext) (AuthObservation, error)
    Logout(ctx context.Context, wan WANContext) error // 可明确返回 ErrNotSupported
}
```

`PortalInfo` 包括已验证的官方 URL 及所需 allowlist；`AuthObservation` 区分 VERIFIED / AUTH_REQUIRED / UNKNOWN，附可脱敏诊断原因。`WANContext` 包含接口、源 IP、mark、generation，不包含校园网凭证。

- 优先使用校方公开且授权的状态查询；否则采用受控探测端点，例如一个预期返回固定 204 或固定内容的 HTTPS 服务（须正常验证证书），必要时与校方 Portal 重定向探测联合判断。探测端点必须证明真实外网访问能力，且确认不是上游白名单特例；所有探测强制经同一组 WAN。
- 不把探测超时、任意 200、缓存页面或 HTTP 跳转一律视为认证状态。明确 Portal 重定向等可识别信号用于 AUTH_REQUIRED；网络错误或不确定状态单独报告。浏览器成功页、用户点击“认证完成”仅触发探测。
- 只接受经配置允许的官方域名/地址和协议作为重定向目的地；限制重定向次数，阻止任意开放跳转、SSRF 到本地地址；不保存 URL 中敏感查询参数。
- 联网探测有超时和并发上限，个人组的学校登录入口不设倒计时。上游可用性不能作为本地 Owner 身份的证明。无可靠状态接口时 UI 应描述为“出口已验证可用”，不能宣称校方身份已核实。

### 5.5 DNS、设备身份与二层隔离

DNS 是最容易被遗漏的出口归属问题。用户 DHCP 发布本地 DNS 地址；DNS Gateway 根据请求来源和有效 DeviceBinding 分流。对 ACTIVE 组，外部 DNS 转发绑定对应 WAN，使用该 WAN 配置的合规解析器，缓存按组/解析策略隔离；拒绝其他出口代查。对 AUTH_REQUIRED，允许认证必需域名解析；对 UNBOUND，提供本地 Portal/受限接入服务。优先使用 CPI/DHCP option 114 和手动 URL 作为无外网时的发现路径。若旧 CPD 需要公共探测域名解析，必须明确采用受控引导方式且不形成通用 DNS 外网通道；无可用引导时保留手动入口，不伪造任意公网域名响应。

DNS Gateway 可先使用少量已验证的本地 DNS 服务加组绑定转发适配器；确保不与 dnsmasq 的监听端口冲突，dnsmasq 继续承担 DHCP。若使用 openNDS 的动态 Walled Garden，需要验证它依赖的 dnsmasq/nftset 或其他版本特定机制能够与 DNS Gateway 兼容。v1 可先使用管理员确认的官方 IP allowlist，动态域名依赖由实测确定。未认证阶段禁止直接使用外部 DNS、DoT/DoH 旁路；ACTIVE 组正常 DNS/加密 DNS 也只能从所属 WAN 发出。

LAN 上核对 DHCP 租约、邻居记录和当前 IP–MAC 配对，发现冲突即收紧转发并重新核验。普通交换机在本地转发设备间的帧。此模式用于可信局域网，MAC 用于区分设备，本身无法证明设备持有人的身份。

### 5.6 凭证、权限及持久化

- 普通用户校园网账号密码只能在官方校园网页面提交。产品不提供这些字段、不代理登录 HTTP 请求、不保存学校 Cookie、不拦截 HTTPS。
- 管理员使用 OpenWrt 账号登录 LuCI，rpcd 按会话校验读写权限。默认部署使用 HTTPS。BitWebRouter 现场使用 LAN 内的 HTTP 管理入口 `http://192.168.20.1/`。设备门户仅允许管理本设备所属的 WAN。
- Web 进程原则上不具备 NET_ADMIN 权限；通过受权限保护的 Unix socket 调用控制面。所有管理命令验证调用者身份、作用域与参数；不开放任意命令执行。管理员通过独立会话访问管理功能。
- SQLite 持久数据采用受限文件权限，禁止保存明文密码、校园网会话秘密。日志仅记录必要事件、错误和脱敏网络诊断；设置保留周期与轮转，避免闪存高频写入。

## 6. 工程实现规范

### 6.1 推荐技术栈与仓库结构

Go 单守护进程作为控制面（便于 OpenWrt 交叉编译及并发管理），使用标准库 HTTP、成熟 Netlink/nftables 库或安全参数化系统命令；SQLite 驱动须与目标架构交叉编译策略兼容。Web v1 使用服务端渲染模板/少量 JS，无需大型 SPA、Redis、容器运行时或微服务。可按实际已有仓库调整语言与模块组织，但必须保持接口边界及行为一致。

```text
campus-gateway/
  cmd/campus-gatewayd/     # 入口、依赖组装、procd 运行
  internal/
    gateway/               # Group 生命周期、状态协调、reconcile
    store/                 # SQLite schema/migrations、事务
    device/                # 接入发现、绑定、认领、在线判断
    wan/                   # macvlan、DHCP、租约及资源分配
    routing/               # RPDB、nftables、NAT、conntrack、门控
    campus/                # CampusProvider、通用 Portal 适配和 mock
    opennds/               # FAS 上下文、ndsctl、BinAuth 事件
    dns/                   # 本地解析与组绑定的上游 DNS
    web/                   # Owner/Admin API、模板、会话和权限
  assets/                  # 页面资源
  openwrt/                 # UCI 示例、procd init、fw4 include、DHCP hook
  tests/                   # 单元、网络命名空间、OpenWrt VM 集成
  docs/                    # 部署、运行、校园网适配、故障排查
  Makefile
  README.md
```

依赖最小化：同一 daemon 内模块化，不拆为多个网络微服务；如需非 root Web 前端，以本地进程/Unix socket 隔离特权操作即可。网络模块提供 fake backend 供单元测试，真实 backend 操作实际 kernel；避免为每个简单 helper 定义接口。优先实现可验证正确的数据面，而非 UI 动画、复杂前端状态管理。

### 6.2 控制面接口

```go
// 示意契约，按仓库实际类型实现。
type WANManager interface {
    Allocate(ctx context.Context, groupID string) (WANSession, error)
    Release(ctx context.Context, groupID string, generation uint64) error
    Inspect(ctx context.Context, groupID string) (WANSession, error)
}
type RoutingManager interface {
    Reconcile(ctx context.Context, desired PolicySnapshot) error
    RevokeDevice(ctx context.Context, deviceID string) error
    RevokeGroup(ctx context.Context, groupID string) error
}
type AccessController interface {
    Authenticate(ctx context.Context, device Device) error
    Deauthenticate(ctx context.Context, device Device) error
    Inspect(ctx context.Context, device Device) (AccessState, error)
}
```

使用中央协调器对 Group/WAN 状态变更串行化（每组锁或单工作队列）。统一产生 desired policy，再根据实际内核和 NDS 状态 reconcile；区分持久意图与实际状态。跨 SQLite、nft、netlink、openNDS 无单一事务，采用先撤权/后安装、补偿回滚、generation 校验、幂等重试和对账，不假装分布式事务已存在。

### 6.3 HTTP API（v1）

API 前缀 `/api/v1`，JSON，使用服务端 session 和 CSRF；返回稳定错误码（如 `WAN_CAPACITY_EXCEEDED`, `DHCP_TIMEOUT`, `AUTH_REQUIRED`, `DEVICE_ALREADY_BOUND`, `CLAIM_PROOF_REQUIRED`, `PORTAL_UNSUPPORTED`, `UPSTREAM_UNKNOWN`）。异步网络操作返回 `202` 和 operation/attempt ID，前端轮询状态，不阻塞长时间 HTTP 请求。

| 方法/路径 | 权限 | 语义 |
|---|---|---|
| POST `/device/session` | 当前设备 | 识别设备，创建或复用设备会话 |
| GET `/device/status` | 当前设备 | 查看归属与认证状态 |
| POST `/device/connect` | 个人组主设备或有效成员 | 恢复所属 WAN，按需发起本次认证 |
| POST `/device/disconnect` | 主设备 | 断开所属 WAN |
| POST `/auth-attempts/check` | 具备登录资格的在线组成员 | 触发同 WAN 探测 |
| POST `/device/claims` | 主设备 | 按 IP 或 MAC 纳管 |
| POST `/device/claims/accept`、`/device/claims/reject` | 目标设备 | 确认或拒绝本机切换 |
| DELETE `/device/members` | 所属设备 | 解除纳管或退出共享 |

LuCI 管理视图通过 ubus 对象 `campus-gateway` 调用 `status` 和 `disconnect`。rpcd 分别校验插件的读权限和写权限。

管理配置可以先通过 UCI/CLI 完成，无须为每个系统配置设计公开 HTTP API。FAS 的签名/令牌验证按实际版本支持的安全方式实现，不直接信任 URL 中客户端自称的 MAC、IP 或 token。

### 6.4 运维、重启与配置

- 使用 `/etc/config/campus-gateway` 或单一等价配置，集中管理物理上联、LAN 设备、路由表和 mark 范围、Portal allowlist、探测 URL、容量、超时、身份策略和持久数据路径。示例配置不含真实账号及密钥。
- procd 管理启动、停止、重启；网络 hotplug、DHCP hook、BinAuth hook 仅发送事件，由中央协调器处理。对重复/乱序/丢失事件通过定期 reconcile 修复。应用 fw4 reload 后重新检查动态规则和静态拒绝基线。
- 启动顺序：先确认控制台恢复路径和静态拒绝基线 → 加载配置/DB → 探测运行环境及 mark/路由表冲突 → 枚举自有残留资源并清理/接管 → 启动 Web/NDS 集成 → 按需重建 WAN → 重新验证上游状态 → 恢复合格成员。不得因 DB 中旧 ACTIVE 或 NDS 恢复认证而直接开外网。
- 关闭顺序：先撤销普通用户门控，停止新分配和认证，再回收自有资源。断电由启动 reconcile 和 gate TTL 补救。
- 提供 `doctor`/诊断命令：报告目标包版本、内核能力、WAN 和 LAN 状态、ARP/DHCP 结果、路由表/mark 冲突、实际 nft chains、NDS 状态、DNS 归属、各组一致性及未验证事项。默认脱敏输出。
- 指标至少包含：各状态 WAN 数、当前设备/组数量、分配延迟、DHCP 失败率、认证探测结果、资源回收失败、规则对账失败、按组字节数（可选）。所有计数按本地观测定义，不等于校园网计费。

### 6.5 可选的个人 WAN 分流

0.6.0 在设备门户 `/portal` 提供 Clash 开关和运行状态。首次可用直连配置启用 Mihomo，从顶部「Clash」打开本地托管的 metacubexd，使用面板的远程配置操作加载个人配置、选择节点和查看连接。同组成员自动使用该 WAN 的规则，无须在终端上设置代理。LuCI 继续承担管理员运维。

每个启用分流的 WAN 启动一个低权限 Mihomo 进程。静态面板文件共享，每个实例使用独立的网络环境、工作目录和控制 socket。门户根据当前设备会话与实时归属定位实例，校验主设备权限后转发指定的面板操作。HTTP 请求与 WebSocket 均须执行权限检查，在归属改变或 WAN 回收时终止原有访问。用户配置可提供节点、策略组、规则及受支持的 provider。监听地址、控制器、文件路径和出口绑定由网关生成，导入时给出具体的不兼容项；订阅令牌和节点凭据从日志及状态接口中排除。[Mihomo 控制接口](https://wiki.metacubex.one/en/config/general/) · [metacubexd 面板](https://github.com/MetaCubeX/metacubexd)

校园网登录和认证探测始终经所属逻辑 WAN 直连。认证通过后才允许获取订阅、解析节点和转发成员业务。成员的 TCP、UDP、DNS 按所属 WAN 交给相应实例处理。无论规则选择直连还是代理，出站连接都限定在该逻辑 WAN。代理进程故障时关闭该组的业务转发，门户保留关闭分流、恢复直连的操作。

同组仍有在线成员时继续运行。达到本组空闲回收条件后撤销流量许可，停止实例并回收资源。网关持久保存个人组的设备绑定、WAN MAC、Clash 订阅或配置、启用状态和面板选择的节点。任一有效成员可率先重新登录并恢复整组出口。每次重建 WAN 都重新探测校园网状态。代理在订阅加载并恢复仍可用的节点选择后开放转发。订阅已移除的节点使用当前策略组的默认选择。验收时让 A、B 分别使用不同订阅，并将第三台设备纳入 A；核对业务、DNS 和订阅更新的实际出口，以及成员越权、上游认证失效、代理崩溃和槽位复用后的隔离。在目标硬件上测量同时开启多个实例的内存占用，再确定容量。

### 维护设备

BitWebRouter 使用 `192.168.20.1/24`，通用实验镜像出厂使用 `192.168.30.2/24`。同一 LAN 上由管理员登记维护设备已有的静态 IP 和 MAC，在线设备支持按指定 IP 探测 MAC。网关按实际 ARP 观测确认配对；冲突期间暂停相关设备转发。同一 MAC 的新地址经探测确认后恢复原维护组和登录角色。

维护组拥有独立逻辑 WAN，并指定一台设备运行已有的自动登录程序。认证前只有该设备可经维护 WAN 访问允许的登录服务。验证成功后，组内在线成员共用该出口。普通用户无法自助认领或移除维护设备。组内全部设备离线满十分钟回收出口，保存登记和出口身份供再次接入。

## 7. 验收标准和测试矩阵

### 7.1 实验环境

在 OpenWrt VM 的 LAN 外模拟普通交换机，设备 A、B、无浏览器终端和未绑定设备都经同一条链路进入网关。WAN 外的 mock campus 提供 DHCP、官方登录页、认证状态和记录源地址的测试服务。模拟 DHCP 变化、会话失效和进程重启，再在授权现场验证真实校园网。

### 7.2 必测用例

| ID | 场景 | 通过条件 |
|---|---|---|
| T01 | 单 LAN 启动 | 一条 LAN 接普通交换机，一条 WAN 接模拟校园网，预检和服务启动成功 |
| T02 | 未绑定设备 | 可访问本地门户，普通外网转发和管理操作被拒绝 |
| T03 | 两组同时认证 | A/B WAN MAC 与 IP 均不同，官方 Portal 请求经各自 WAN，两个组独立联网 |
| T04 | 认证阶段隔离 | 只能访问批准的认证目标；同组有效成员可并行打开登录页，其他组不能借用该出口，一般公网仍阻断 |
| T05 | 官方凭证不经产品 | 浏览器登录直接到官方域名，产品 HTTP/日志/DB 不出现校园网密码、表单和 Cookie |
| T06 | 两设备同组 | 两设备从同一 WAN 发包，组内新增设备不新建 WAN |
| T07 | 哑终端 | 从另一台设备输入目标的当前 IP 或 MAC，直接纳入已有 WAN |
| T08 | 未认证哑终端 | 允许保存合法绑定，但在组认证完成前无外网 |
| T09 | 目标确认 | 目标已有独立 WAN 时须由本机确认，过期或重放的请求被拒绝 |
| T10 | 跨组认领和越权 API | A 不能访问/修改 B 的设备；同设备双重归属或未经证明的抢占被拒绝 |
| T11 | 设备移除 | 已建立的 TCP/UDP 流量立即被门控阻断，旧连接清理，不影响同组其他设备 |
| T12 | Owner 离线 | 其余在线成员继续访问；无流量但仍在线不触发回收 |
| T13 | 全部离线及重连 | 确认离线后进入 IDLE，宽限期内恢复不重复分配；超时后完整回收 |
| T14 | 认证失效/重新认证 | 失效组阻断；另一组不受影响；官方重新认证后合格成员恢复 |
| T15 | WAN 掉线/路由表丢失 | 原组无法外网访问，无任何回退至物理上联或其他组出口的包 |
| T16 | DHCP 失败/IP 冲突/IP 改变 | 不开放异常 WAN；回滚/清理旧连接；重新验证新租约和认证 |
| T17 | 守护进程 kill/restart | 在配置的门控 TTL 内普通用户外网阻断，无越权；恢复后重新核验 |
| T18 | fw4 reload/openNDS restart | 静态拒绝基线始终有效；不会由 NDS 旧授权绕过上游状态 |
| T19 | OpenWrt reboot | 设备归属持久化；旧 WAN 状态不被信任；管理员可从 LAN 登录 |
| T20 | DNS/IPv6/flow offload | A/B DNS 外部请求各走本组；未认证不能借 DNS/IPv6 上网；卸载不绕过撤权 |
| T21 | 并发和容量 | 同组并发 connect 只产生一个 WAN；达到容量返回明确错误，无资源泄漏 |
| T22 | 过期回调/租约事件 | 旧 generation 不影响复用后的新 WAN，不误授权或误释放 |
| T23 | 配对变化 | 成员换 IP 后保留 MAC 归属，原 IP 被不同 MAC 使用后不继承旧组 |
| T24 | 管理权限 | 同一 LAN 上验证管理员登录、会话隔离、CSRF 和越权拒绝 |
| T25 | 注销不支持/失败 | 本地先撤权并回收，不造成资源泄漏；报告上游自然超时的不确定性 |
| T26 | 原生 Portal 兼容性 | 真机验证 HTTP 捕获、官方 HTTPS、必需域名、SSO/验证码、返回状态页和真实状态探测 |
| T27 | 稳定性 | 建议 100 次 WAN 分配/回收循环；无残留 cwan、DHCP 进程、路由、mark、NAT 或失效动态许可 |

### 7.3 验证手段

用上游 `tcpdump` 和 mock campus 服务日志验证出站源 MAC/IP；`ip link`, `ip addr`, `ip rule`, `ip route show table ...`, `nft list ruleset`, `conntrack`, `ndsctl status/json` 检查真实内核状态。测试必须证明没有错误出口，而不只是证明正确出口有流量；特别是 T11、T15、T17、T18、T20 需要持续发包观测。对使用的硬件桥接/无线转发和 offload 做真实测试，不能从软件规则存在推断二层隔离必然有效。

性能只设置初始工程目标：默认直连保持内核转发，启用分流的 WAN 单独测量代理开销，新增组不触发全局网络重载，不中断其他活动组；记录 WAN 分配耗时、资源消耗、吞吐及回收耗时。具体性能指标根据目标硬件实测后确定。

<a id="single-lan-plan"></a>

## 8. 单 LAN 实施计划与交付物

现场只有两个物理接口。WAN 接校园网，LAN 接普通交换机，用户设备都在同一 IPv4 子网。交换机使用默认配置即可。OpenWrt 看到同一个 LAN 上的多个设备 MAC，校园网看到同一个物理上联上的多个逻辑 WAN。逻辑 WAN 由 OpenWrt 创建，每个都有独立的上游 MAC、DHCP 租约和路由表。

0.2.0-r1 以此接线为基线，复用动态 WAN、官方登录跳转、DNS 和策略路由。下表列出实施内容及验收条件。

| 阶段 | 修改内容 | 验收条件 |
| --- | --- | --- |
| 1. 单 LAN 启动 | 使用现有 LAN 地址和 WAN 上联。以设备 MAC 识别同一入口的终端。沿用已有的 LAN DHCP 服务。用户从 LAN 访问 HTTPS 门户，管理员使用路由器现有的 LuCI。 | 仅配置 LAN、WAN 和站点认证参数即可通过预检并启动。管理员使用 OpenWrt 账号登录 LuCI，普通设备会话无法读取管理数据或执行管理操作。 |
| 2. 各设备独立上网 | 按 LAN 侧设备 MAC 识别终端，结合 DHCP 和邻居记录核对 IP。设备第一次访问门户时按需分配一个逻辑 WAN，浏览器前往校园网官方页面登录。同一设备重复打开门户复用自己的 WAN。 | 两台设备从同一 LAN 口接入，独立登录后使用不同上游 IP。撤销其中一个上游会话，另一台仍可上网。 |
| 3. 用户自助纳管 | 用户在自己的门户输入在线目标的 IP 或 MAC。没有独立 WAN 且未被纳管的目标直接加入发起设备的 WAN。已有独立 WAN 的目标由目标设备确认切换。已归属其他组的设备需先解除原绑定。管理员不参与日常纳管。 | 分别用 IP 和 MAC 纳管无浏览器终端，从模拟校园网观测共享出口。已有 WAN 的目标在确认前继续走原出口，确认后才切换。 |
| 4. 归属失效与回收 | 确认被纳管设备换了 IP，或原 IP 换了 MAC 时，撤销旧转发许可并按 MAC 确认当前归属。按 WAN 下所有在线成员判断是否为空。共享 LAN 的链路状态无法说明单台设备是否离线，须结合单设备可达性判断。 | 主设备离开而成员在线时保留 WAN。没有业务流量但仍可达的设备继续占用 WAN。最后一台离线后开始计时，600 秒内有效成员重连就取消回收，按所选保留策略释放接口、租约和路由。 |
| 5. 单 LAN 验收与发布 | 在 OpenWrt VM 外侧模拟一台普通二层交换机，所有终端通过同一条链路连接网关。执行上述用例，以及控制器重启、fw4 重载、路由丢失、卸载回滚回归。重建签名 APK 和默认停用的 UEFI VMDK、IMG。 | 在测试记录中保存单一 LAN 入口的拓扑、各终端 MAC、上游看到的出口地址、配对变化和回收时间。分别记录模拟校园网与真实校园网的验证结果。 |

本计划默认将管理员视为同一 LAN 上持有管理凭据的运维角色。管理登录和会话由 LuCI 提供，运维操作由 rpcd 授权。普通交换机可直接转发同网段设备之间的帧，网关能控制经过它的上网流量。该拓扑的验收范围为可信局域网中的出口分配和共享，设备间二层隔离不计为网关能力。

发布时同步更新单 LAN 示例配置、部署与回滚步骤、校园网适配说明和测试报告。旧版实验的测试记录应保留并注明拓扑，单 LAN 模式须用新测试给出证据。

## 9. 部署前仍需确定的事项（不得由 Codex 臆造）

1. OpenWrt 版本、CPU 架构、可用存储、实际 WAN 和 LAN 设备名，以及 LAN 地址和 DHCP 来源。
2. 官方认证 URL、必要依赖和端口、状态探测、会话有效期、注销能力，以及学校对出口 MAC/IP 的校验。
3. 本地门户的 HTTPS 域名与证书来源，以及 LuCI 的 HTTPS 地址和端口。
4. 校园网允许的并发 WAN、DHCP 地址及账号会话限制。软件上限为 128 个动态 WAN，校园网允许的 MAC 数和可用租约由站点实测确认。

## 10. 技术参考（实施时锁定对应版本并核对）

- openNDS FAS：[Forwarding Authentication Service](https://opennds.readthedocs.io/en/stable/fas.html)
- openNDS BinAuth/FAS 配置：[Configuration Options](https://opennds.readthedocs.io/en/stable/config_fas.html)
- openNDS preemptive auth、mark 等：[General Configuration](https://opennds.readthedocs.io/en/latest/config.html)
- openNDS Walled Garden：[Access Control](https://opennds.readthedocs.io/en/latest/config_access.html)
- openNDS `ndsctl`：[Using ndsctl](https://opennds.readthedocs.io/en/stable/ndsctl.html)
- openNDS 版本差异（auto_run、IPv6、offloading）：[What's New](https://opennds.readthedocs.io/en/stable/whatsnew.html)
- OpenWrt firewall4 include：[nftables.d README](https://github.com/openwrt/firewall4/blob/master/root/usr/share/nftables.d/README)
- Linux RPDB：[ip-rule(8)](https://manpages.debian.org/trixie/iproute2/ip-rule.8.en.html)
- Linux Netlink Go 库：[vishvananda/netlink](https://github.com/vishvananda/netlink)
- nftables Go 库：[google/nftables](https://github.com/google/nftables)

本文为设计与执行规范，不是已实现软件，也不是已通过真实校园网测试的部署配置。
