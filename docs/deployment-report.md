# CampusWrt UEFI 构建与部署验证

2026-12-04（JST）。Developer bootstrap 基于官方 OpenWrt 25.12.6 `r33311-981c978eff`，目标 `x86/64`、`generic`。本次生成 UEFI `.img.gz` 和 ESXi 导入用 VMDK。

## 构建记录

- 已核实官方发布 GPG 签名、ImageBuilder SHA256 与 8 个 APK 仓库索引签名。使用缓存运行 `make firmware OFFLINE=1`。Core、Pro 和 Developer 的实际安装清单分别为 196、267 和 315 个包。Developer 使用内核 `6.12.112`、`firewall4`、`nftables-json` 和 openNDS `10.3.1-r3`。
- `mtr-nojson` 和 `sqlite3-cli` 对应规范中的 MTR 和 SQLite CLI。官方索引缺少可选的 `perf` 和 `bpftool`。该次启动底座构建未包含自研网关包。
- ImageBuilder 的 FAT 启动分区原为 Linux GPT 类型，尾部 padding 使备份 GPT 偏离磁盘末尾。构建脚本将第一分区标为 ESP 并修复备份 GPT，保留分区起点和 PARTUUID。最终 `sgdisk --verify` 通过，ESP 内的 `EFI/BOOT/BOOTX64.EFI` 是 x86-64 EFI 程序。ext4 根分区为 2048 MiB。
- 单文件 `streamOptimized` VMDK 的虚拟容量为 2,164,555,264 字节。`qemu-img compare` 与 `.img.gz` 解压所得磁盘逐字节相同。交付目录 `SHA256SUMS` 和离线构建缓存的 SHA256 校验均通过。

## 验证范围

| 验收项 | 状态 | 证据或后续验证 |
| --- | --- | --- |
| OW01 构建、签名、包与 ABI | tested-in-lab | 构建日志、三档 manifest、包锁、索引摘要和 SHA256。 |
| OW02 UEFI 与网卡 | tested-in-lab | 使用 QEMU 8.2.2 TCG、Ubuntu Jammy OVMF、4 vCPU、2 GiB、PVSCSI 和 VMXNET3 验证。目标 ESXi 的实际资源与启动仍需核实。 |
| OW03 管理入口与网络配置 | tested-in-lab | 控制台可用，隔离管理客户端可访问 `192.168.30.2` 和 LuCI HTTPS 登录页。该次测试验证启动底座的本地管理服务。 |
| OW04 默认转发限制 | tested-in-lab | 默认 WAN/WAN6 不启动，openNDS、远程管理服务和流量卸载保持关闭。两个可达测试端点间的 IPv4、IPv6 转发均被阻断，临时显式放行后两项均通过。 |
| OW05–OW13 多账号、AP、DNS、故障、性能、回滚和身份 | blocked | 需要自研网关实现、现场拓扑或校园网条件。 |
| OW14 存储、重启与升级 | tested-in-lab | ext4 测试标记在暖重启与关机再启动后均保留。默认防火墙、openNDS 和远程管理服务的状态复核通过。升级、独立数据盘与回滚待后续验证。 |

串口记录见 [关机再启动](../build/logs/uefi-smoke.log) 和 [暖重启](../build/logs/uefi-smoke-warm-reboot.log)。`make test-firmware` 执行关机再启动验证。

本次没有连接真实 ESXi 主机、校园网或现有 FIT AP/AC。首次导入及接线见 [操作说明](../README.md)，单 LAN 目标见[产品规格](../CampusGateway-SPEC.md)。
