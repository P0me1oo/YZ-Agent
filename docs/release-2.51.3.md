# YZ-Agent v2.51.3 发布核验

正式版于北京时间 2026-11-30 02:51:32 发布。基于 v2.51.2，由固定提交 `0c8fd89efc2bd484069c31d9dbd5f9dcbbe4b1ba` 构建。

[GitHub Release](https://github.com/P0me1oo/YZ-Agent/releases/tag/v2.51.3) · [CI 构建与测试](https://github.com/P0me1oo/YZ-Agent/actions/runs/46295833032)

## 验证结果

- 阿里云香港和阿里云日本的只读检查均确认，前往落地时使用阿里云主网卡的默认路由。云平台返回的公网绑定与面板认证心跳看到的地址一致。线上运行验证需在升级前置后进行。
- 本地 Go 竞态检查覆盖服务、防火墙和面板通信。新增回归覆盖私网来源补查、严格的主网卡与默认路由核对、地址拒绝、重定向拦截及共享缓存。
- GitHub 完整回归、Mihomo WireGuard 客户端、安装器检查和 UFW／firewalld 配合 nftables／iptables 的四组原生检查均通过。
- Linux amd64 和 arm64 构建来自同一干净提交，两个核心保持 YZ-sing-box `v1.16.0` 和 YZ-Xray-core `v0.0.0-20261116081756-36f4516090e3`。amd64 实际运行版本和提交均匹配，安装脚本与标签内源码逐字节一致。
- 12 份正式附件匿名下载通过。大小和 SHA-256 与 GitHub 记录一致，官方 SHA256SUMS 中的 11 份文件也逐一匹配。

## 升级范围

通过面板「服务器管理 → 升级」更新阿里云香港和阿里云日本的前置 Agent。中转来源核对沿用现有的面板接口，回退版本为 `v2.51.2`。本次交付 GitHub 安装附件。 [中转来源限制](relay-firewall.md)

## 附件 SHA-256

| 附件 | SHA-256 |
| --- | --- |
| SHA256SUMS | `e1a8c0d3099df4e47c033cd3d80acbdb2472c67430d6d5adcfb838c0975d2fca` |
| install.sh | `f2b218f977a56695df20be27c71ef065ad513b2257f7c8c35abaa1c8650a69df` |
| xbctl-linux-amd64 | `c36a558c754246f0e73143b12704d0b053420597e4aedf27cf3a2abd2ee78971` |
| xbctl-linux-amd64.buildinfo.txt | `1370483ff7db6f16d528b11b44c31bc0199d80c0d54e89b0256f8fcfe258446d` |
| xbctl-linux-arm64 | `ee0143561f6b95752315a55ef419fdf271719469266645b4df8a18d79f8f3401` |
| xbctl-linux-arm64.buildinfo.txt | `7eda9acee56e7e416b624416794749a23fe798cd8e9511c93f71a98a68fc43c7` |
| xboard-node-linux-amd64 | `f9bb018527b1a7ad52cc666d49f51fbc7f4ab633694dd6efbcfc01aaaaa5a26a` |
| xboard-node-linux-arm64 | `ccad33dc72f628516c1a5134a0a0ed220907ed862d170b9335688328e74f13b3` |
| yz-agent-linux-amd64 | `f9bb018527b1a7ad52cc666d49f51fbc7f4ab633694dd6efbcfc01aaaaa5a26a` |
| yz-agent-linux-amd64.buildinfo.txt | `f09dfbedeb71cce4bbc61d09a31ed5cb953455b7444daf0ae5c21ccaab1ae317` |
| yz-agent-linux-arm64 | `ccad33dc72f628516c1a5134a0a0ed220907ed862d170b9335688328e74f13b3` |
| yz-agent-linux-arm64.buildinfo.txt | `7c1983d6e9529237f91216d93d518224e6caaf009793471152c984c190155ba8` |
