# YZ-Agent v2.51.4 发布核验

正式版于北京时间 2026-11-30 03:58:03 发布。基于 v2.51.3，由固定提交 `0829275d5c68e2bb07ce73a9dd02445e4433225c` 构建。

[GitHub Release](https://github.com/P0me1oo/YZ-Agent/releases/tag/v2.51.4) · [CI 构建与测试](https://github.com/P0me1oo/YZ-Agent/actions/runs/46302185475)

## 验证结果

- 防火墙和服务两个 Go 包的本地竞态检查通过。新增测试覆盖仅补装 ipset、使用已准备好的工具、保留已选后端、来源未核对时不安装以及安装失败时不写入规则。
- GitHub 完整回归、Mihomo WireGuard 客户端、安装器检查和 UFW／firewalld 配合 nftables／iptables 的四组原生检查均通过。
- Linux amd64 和 arm64 来自同一干净提交，两个核心保持 YZ-sing-box `v1.16.0` 和 YZ-Xray-core `v0.0.0-20261116081756-36f4516090e3`。amd64 程序实际输出版本和提交均匹配，安装脚本与标签内源码一致。
- 12 份正式附件匿名下载通过，大小和 SHA-256 与 GitHub 记录匹配，官方 SHA256SUMS 的 11 个条目也逐项核对通过。
- 在缺少 ipset 的 Debian 13 与 UFW 环境通过面板实际升级。Agent 自动安装 ipset 和系统包依赖，随后应用 TCP 和 UDP 的来源限制，防火墙告警清除，中转探测恢复。

## 升级方式

通过面板「服务器管理 → 升级」更新需要自动补装工具的落地 Agent，沿用已有面板接口。回退版本可选 `v2.51.3`。 [中转来源限制](relay-firewall.md)

## 附件 SHA-256

| 附件 | SHA-256 |
| --- | --- |
| SHA256SUMS | `0f5b01f940d1ac41b56f56e22b8eadaea936ca0e936071837b6bfb6c76d3c809` |
| install.sh | `f2b218f977a56695df20be27c71ef065ad513b2257f7c8c35abaa1c8650a69df` |
| xbctl-linux-amd64 | `b0619682ed68794a0f65c6556fec185b480f3cc4aa4f58129da853a2e6ed8343` |
| xbctl-linux-amd64.buildinfo.txt | `f6f4d042c193b741618378f3e3a6383476522241971869cd56afd18690653d44` |
| xbctl-linux-arm64 | `3ddd3117e285973630ea8de5b32448ca926122d8bb79e9c2f672ca66f9df36b6` |
| xbctl-linux-arm64.buildinfo.txt | `84f2e6f6dce3408d1928dbae8d4f5f6f8cbfbbdb8d1d3236c69ecc3897fa95a5` |
| xboard-node-linux-amd64 | `06f3837776336ec7d9c6c3b5ece842c22fca110520439472c158d5f3442acebe` |
| xboard-node-linux-arm64 | `4c17b5112bf4b9b2d7127780f89b1ad5add05dfd77df1abfbca438a7d2d125b8` |
| yz-agent-linux-amd64 | `06f3837776336ec7d9c6c3b5ece842c22fca110520439472c158d5f3442acebe` |
| yz-agent-linux-amd64.buildinfo.txt | `e268bbcad7226f298ef85706f7e43947c6dc70d4c2516a4c6b8c62ed909c99b3` |
| yz-agent-linux-arm64 | `4c17b5112bf4b9b2d7127780f89b1ad5add05dfd77df1abfbca438a7d2d125b8` |
| yz-agent-linux-arm64.buildinfo.txt | `e5283fda2181770654a9696030d0780334e0a7913c09091d8f9d95972885bad4` |
