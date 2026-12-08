# YZ-Agent v2.59.2 发布记录

北京时间 2026-12-09 06:29 发布，固定源码为 `e905c992ed2c6b30729fbb89ceb78f87be345d6f`。本版修复旧版面板健康检查结果保留、多落地单轮探测覆盖、Linux 双栈 UDP 监听识别、落地防火墙重复告警以及 sing-box 路由拦截运行日志噪音，并启用并行分片发布流水线。[GitHub Release](https://github.com/P0me1oo/YZ-Agent/releases/tag/v2.59.2)

## 升级

旧版 YZboard 的节点通过面板服务器管理的单台或批量升级入口更新 Agent，无需调整面板或节点配置；固定回退版本为 `v2.59.1`。

## 构建与附件

GitHub Actions 通过 7 个并行测试分片、4 种原生防火墙组合与双架构并行构建完成门禁校验，单轮冷启动关键路径由原 22 分钟缩短至约 5 分半。[正式发布流程](https://github.com/P0me1oo/YZ-Agent/actions/runs/48174640011)

从公开下载入口核验了全部 12 份附件：双架构的 Agent 与管理程序均包含上述固定提交且 `vcs.modified=false`，历史程序名附件与对应 Agent 逐字节一致，amd64 程序实际回报版本为 `v2.59.2`。

| 文件 | SHA-256 |
| --- | --- |
| `yz-agent-linux-amd64` | `1783145a7206b7f17e4094456ca9763600ead06db122cd9565993f2418ea7140` |
| `yz-agent-linux-arm64` | `bf6330a4141e596aecf48b8734932ab6c828850d2657afe09d3d1df7d46fe3c3` |
| `SHA256SUMS` | `cd4b2312ae33159785445f80057b0640227ab12fd8f02bd1c72504106570acb7` |

首轮运行中 `singbox-core` 分片的 Reality 监听用例遇到测试宿主机临时端口占用，单独重跑该分片（约 3 分钟）通过并完成发布，无需重跑其余 12 个已通过任务。
