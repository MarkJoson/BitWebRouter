# Campus Gateway / CampusWrt

接线为校园网接 WAN、普通交换机接 LAN。BitWebRouter 的用户网段为 `192.168.20.0/24`，网关为 `192.168.20.1`。Campus Gateway 按设备 MAC 分配逻辑 WAN，用户直接在校园网官方页面登录，也可输入另一台设备的 IP 或 MAC 共享自己的出口。连续 10 分钟没有在线成员的 WAN 自动回收。[BitWebRouter 现场配置](sites/BitWebRouter/README.md)

镜像默认使用 Material 主题和简体中文。管理员登录 OpenWrt 后，在 **LuCI → 服务 → 校园网关** 查看网关状态或断开指定出口。普通用户在设备门户 `/portal` 登录校园网和自助纳管。主设备可在「我的 WAN · 代理与分流」导入自己的 HTTPS 节点订阅或 Clash YAML，启用 Mihomo 后从本地 metacubexd 面板切换节点。个人组内任一有效成员都能先登录。即使网关服务重启或 WAN 已回收，也会恢复原组、Clash 配置、启用状态和上次选择的可用节点。

维护设备可以保留自己的静态 IP，由管理员登记并指定一台设备自动登录校园网，同组共用一个独立出口。[维护设备设置](docs/deployment.md#维护设备共用一个-wan)

0.5.0-r1 支持最多 128 个按需创建的 WAN 组，提供 [核心服务 APK](dist/gateway/campus-gateway-0.5.0-r1.apk) 和 [LuCI 插件 APK](dist/gateway/luci-app-campus-gateway-0.5.0-r1.apk)。预装 0.4.1-r1 的镜像见 [Developer 实验镜像](dist/campuswrt-25.12.6-developer-gateway-lab-x86-64-uefi/)。实验镜像默认停用，填写站点参数后启用。构建、启用和回滚见 [实验部署](docs/deployment.md)，校园网接入参数见 [Provider 配置](docs/campus-provider.md)，验收状态见 [测试报告](docs/test-report.md)。

以下保留原 Developer 启动底座的构建与 ESXi 导入说明。其中启动底座镜像和实验镜像均使用 UEFI、2048 MiB ext4 根分区及 PVSCSI 磁盘。

## 镜像与构建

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
