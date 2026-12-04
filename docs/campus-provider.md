# CampusProvider 配置

`provider: https` 使用管理员配置的官方 HTTPS URL 和固定认证目标。对每个必需的主机、IPv4 地址和 TCP 端口设置一个 `portal_targets` 项。预认证 DNS 从该列表回答，openNDS 和内核门控使用同一组目的地址和端口。默认配置中的 `.invalid` 域名及文档地址须替换。

`probe_url` 应指向校方认可或站点控制的固定 HTTPS 端点，在有效外网连接上返回 204。配置 `probe_ip` 作为连接地址，TLS 验证仍使用 URL 的主机名；私有测试 CA 可由 `probe_ca` 指定。探测请求绑定 WAN 设备、源地址和策略 mark。指向批准 Portal 的重定向表示需要认证，超时和其他响应视为不确定。

部署前实测学校的多源 MAC 策略、Portal 跳转、必需域名、SSO 和验证码、会话期限以及 IP 变化后的行为。带未知动态参数的 Portal、动态依赖或需要本机真实 MAC 的协议须实现并验证专用 Provider。浏览器始终直接访问官方站点。通用 Provider 当前没有上游注销协议，断开会先撤本地许可，校方会话可能等待自然超时。

BitWebRouter 使用 `provider: bit-srun`。将 `portal_url` 设为 `http://10.0.0.55/index_8.html`，并在 `portal_targets` 中仅配置主机和 IP 均为 `10.0.0.55`、端口为 80 的一项。设备经自己的 WAN 直接打开深澜网页。网关可用 HTTP 探测识别学校的认证跳转，只有该 WAN 的 HTTPS 探测得到 204 后才允许上网。局域网用户门户的传输协议由 `portal_http` 单独控制。

`provider: mock` 仅用于隔离测试。fixture 的认证状态按 WAN 源地址维护，独立记录 Portal、探测、DNS 和模拟互联网收到的源 IP。
