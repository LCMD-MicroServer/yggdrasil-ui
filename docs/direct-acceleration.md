# 直连加速（内置 yggdrasil-jumper）

「直连加速」页把 [yggdrasil-jumper](https://github.com/one-d-wide/yggdrasil-jumper) 内置进本应用。当本机与其他 Yggdrasil 节点之间存在会话时，两端各自尝试用 NAT 打洞在公网上建立一条直连 peering，让流量不再经过中间节点，从而降低延迟。

```
原本：  A → 中间节点 → B
之后：  A ←──── 公网直连（打洞建立）────→ B
```

沿用上游的实现方式：

1. 通过 admin socket 监视会话，只对**正在实际交换数据**的节点尝试打洞；
2. 先在对端 `listen_port` 上做一次「防火墙穿越」：确认对端也运行了 jumper，并在两端本地防火墙上打洞；
3. 双方在该通道上交换 STUN 探测到的公网地址与一个随机共享密钥；
4. 双方同时向对方公网地址发送带 HMAC 的 STUN 报文完成打洞，并用同一个端口握手；
5. 成功后把这条直连注册成 router 的一条 peering，由 router 自己改路由。

**打洞失败不会影响原有连接**，流量继续走原来的路径，因此这一功能是纯增益项，**默认就是开启的**：应用启动时会自动拉起 jumper，不需要先做任何配置。

界面上的配置项会持久化到 `data/jumper.json`：

| 项 | 说明 |
|---|---|
| 启用直连加速 | 总开关，默认**开启**；关闭会立即结束后台进程并记住 |
| Yggdrasil 网内端口 | 在 Yggdrasil 覆盖网内互相探测用的 UDP 端口（默认 `4701`），**两端必须一致**。公网侧的探测端口由内核随机分配、经 STUN 发现，并被所有对端复用 |
| STUN 服务器 | 探测本机公网地址用，每行一个 `host:port`。默认是**国内实测可用**的列表（见下），页面上有「填入实测可用的服务器」一键恢复 |
| Peering 协议 | 与 router 建 peering 用的协议；`tcp` 会被转成打洞端口上的 KCP |
| 日志级别 | 传给 jumper 的 `--loglevel`，排查打洞失败时用 `debug` |
| IPv4 / IPv6 | 允许用于打洞的地址族 |
| 异常退出自动重启 | 意外退出后按 5s→60s 退避重启；**连续 5 次启动后秒退会暂停重试**并在状态里报错，避免打洞端口被占用时无限重启 |

状态区显示二进制与版本、进程与运行时长、已建立直连次数、打洞失败次数、当前直连 peering 数、重启次数、最近退出/错误，以及实时日志尾部。当前直连 peering 数按「remote 是回环地址的已连接 Peer」统计 —— 那正是 jumper 注入的桥。

> 想彻底关掉：在界面上取消「启用直连加速」并保存，或在配置里设 `enabled = false`；也可以给应用传 `--jumper-binary=''` 让它认为二进制不可用。

## 默认 STUN 服务器（国内实测）

默认列表按实测延迟排序，并保留两个国外服务器兜底 —— 查找时只要有一个能响应就够用（`stun_randomize = true` 会打乱顺序，避免所有客户端压在同一台服务器上）：

| 服务器 | 实测 RTT（开发机 / 微服盒子） |
|---|---|
| `stun.hitv.com:3478`（芒果 TV） | 8ms / 7ms |
| `stun.douyucdn.cn:18000`（斗鱼） | 18ms / 22ms |
| `stun.chat.bilibili.com:3478`（B 站） | 21ms / 20ms |
| `stun.miwifi.com:3478`（小米） | 22ms / 20ms |
| `stun.cdnbye.com:3478` | 233ms / 287ms |
| `stun.cloudflare.com:3478`（兜底） | 177ms / 177ms |
| `stun.l.google.com:3478`（兜底） | 173ms / 202ms |

同一次测试中确认**不可用**、不要填进配置的：`stun.qq.com`、`stun.syncthing.net`、`stun.nextcloud.com`、`stun.ekiga.net`、`stun.mixvoip.com`、`stun.voipgate.com`、`stun.schlund.de`。

> STUN 只用于「发现自己的公网地址」，默认每 25 秒最多查一次，不参与数据转发，因此换用哪台服务器都不影响吞吐和延迟；只有查不通时会导致打洞无法开始。

> 「高级配置（TOML）」文本框会**完全替换**表单生成的配置，因此上游全部选项（`wireguard` 桥接、`yggdrasil_dpi`、`whitelist`、重试与时间对齐参数等）都能直接使用。注意上游配置解析禁止未知键，写错键名会导致 jumper 拒绝启动。

## 关于内置的 jumper

- 源码随仓库放在 `jumper/`（上游 v0.4.1，**GPL-3.0**；本应用自身为 MIT，二者以独立进程方式共存）。构建镜像时用 Alpine 自带的 `rust`/`cargo` 编译出 `/usr/local/bin/yggdrasil-jumper`，运行镜像里只有二进制、不含 Rust 工具链。
- 启动命令为 `yggdrasil-jumper --config <data>/jumper.conf --loglevel <级别> --no-color --reconnect`；`--reconnect` 保证 Yggdrasil 路由重启后 jumper 会自动重连 admin socket。
- 二进制缺失时界面显示「不可用」并禁用全部控件，其余功能不受影响。只打包了主程序，上游的 `stun-test` 诊断工具没有打包。
