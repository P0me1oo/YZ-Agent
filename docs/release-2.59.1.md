# YZ-Agent v2.59.1 发布记录

北京时间 2026-12-09 02:15 发布，固定源码为 `ba0107667b9dc4c35f096a2f944f577f4a794720`。本版合并了旧版开发线和 `v2.51.4` 正式线。[GitHub Release](https://github.com/P0me1oo/YZ-Agent/releases/tag/v2.59.1)

## 升级

旧版 YZboard 的节点通过「服务器管理 → 升级」更新 Agent。使用中转落地来源白名单时，先将面板升级至 `2.33.0`，再升级前置。WireGuard 的 IPv4 兼容性修复随 Agent 生效，主机可以继续关闭 IPv6。

## 构建与附件

GitHub 完成了全量测试、四种原生防火墙组合以及两个 Linux 架构的构建。[正式发布流程](https://github.com/P0me1oo/YZ-Agent/actions/runs/48119207541)

从公开下载入口校验了 12 个附件。两个架构的 Agent 及管理程序均含上述提交的构建信息，历史程序名的下载文件与相应 Agent 一致。amd64 程序实际报告 `v2.59.1`。

| 文件 | SHA-256 |
| --- | --- |
| `yz-agent-linux-amd64` | `7a73f70d9e8be3edcd0d2b98a1ac3313109f7f562df0bccc5c563f3117e90e37` |
| `yz-agent-linux-arm64` | `ffe84e8fc84799dd56c703ed1728e1262ec64478950838d1377364fbcd2922d8` |
| `SHA256SUMS` | `92a68b965c48665d2a29b32de096e07cf106dc926df8af2527066f476b6bb1e7` |

首次运行的证书恢复测试在清理临时目录时遇到后台任务写入；同一标签在第 2 次运行完成发布检查。开发分支随后调整测试收尾，等待异步续期释放文件锁后再退出，五个证书场景带竞态检测连续通过 100 轮。

在 `ipv6.disable=1` 的隔离 Linux 内核中，四种 Xray 与 sing-box 前置、落地组合完成 TCP、UDP 中转，双前置池和面板确认的落地 DDNS 地址均通过验证。
