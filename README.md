# Yggdrasil Host Access

运行一个持久化 Yggdrasil 节点，让其他 Yggdrasil 设备可以访问这台主机；同时保留 TCP 发布规则，用于在容器隔离环境中按端口发布服务。

## 功能

- 持久化 Yggdrasil 身份和 IPv6 地址
- 本地 Docker 和 LazyCat 部署默认使用 host network，使 Yggdrasil `ygg0` 接入宿主机网络命名空间
- TCP 发布规则的创建、编辑、启停和删除
- 目标服务连通性测试
- 端口冲突检测
- 中继 Peer 查看、手动编辑、从 publicpeers 动态列表选择
- 累计连接数与流量统计
- 可观测性：实时吞吐/连接曲线、节点与 Peer 健康状态、事件审计日志（新增）
- LazyCat LPK V2 构建配置

本地 Docker 或 LazyCat 部署启动后，宿主机会获得一个 Yggdrasil IPv6 地址。其他已经接入同一个 Yggdrasil 网络的设备可以直接访问 `[节点 IPv6]:端口`，前提是宿主机上的服务监听了该地址或监听了所有地址，并且防火墙允许访问。

管理服务默认禁止转发到 `localhost`、`127.0.0.1` 和 `::1`，避免绕过 LazyCat 鉴权发布管理接口。发布到 Yggdrasil 的服务不会自动获得鉴权保护，目标服务必须自行处理身份认证。

## 运行监控

顶部导航新增「监控」页，提供以下可观测性能力：

- **节点状态卡片**：IPv6 地址、子网、在线时长、实时进出速率、累计进出流量、连接中的 Peer 数、活跃会话与已知路由数，数据来自 Yggdrasil admin socket（`yggdrasilctl -json`）。
- **流量曲线**：选择「总流量」或任意规则，查看进出吞吐率趋势，支持实时 / 24h / 7d 三个时间窗口。
- **活跃连接曲线**：全节点累计的活跃连接数随时间变化。
- **中继 Peers 表**：当前已连接的 Peer、来源、在线时长与 TCP 延迟。
- **事件时间线**：规则增删改、启停、中继变更、自动选择、节点异常等操作记录。

发布规则列表支持点击展开查看单规则详情：在线时长、活跃/累计连接、出入流量、近 24h 吞吐曲线和最近连接记录（来源、时长、流量、开始时间）。

指标每 5 秒采样一次，多分辨率保存：`data/metrics.json`（1 分钟粒度 24h + 15 分钟粒度 7d）；事件日志保存在 `data/events.json`（最近 500 条）。两者重启后仍然保留。

> 节点健康数据依赖 `yggdrasilctl` 与 admin socket；不可用时监控页会自动降级为「不可用」状态，不影响发布功能。

## 确认发布状态

管理页面顶部会显示节点 IPv6 和网络状态：

- 显示 IPv6 地址表示本机 Yggdrasil 地址已生成；host network 部署时，这也是宿主机的 Yggdrasil 地址。
- 显示 `Yggdrasil 节点已连接` 表示至少有 Peer 连接成功。
- 发布规则列表中显示 `运行中` 表示该端口已经监听在节点 IPv6 上。
- 顶部网络状态会在节点已连接时显示当前 Peer 的平均连接耗时。

整机接入模式下，外部访问格式为 `[节点 IPv6]:宿主机服务端口`。发布规则模式下，外部访问格式为 `[节点 IPv6]:发布端口`。

## 中继选择

设置页支持两种中继管理方式，可随时切换：

**自动管理（默认）**

- 系统定期从 `https://publicpeers.neilalexander.dev/` 拉取在线节点，并发测速后自动选择延迟最低的节点，写入配置并热加载。
- 可配置：节点数量（1-4）、检查间隔（分钟）、测速超时、国家/地区过滤（逗号分隔，留空表示全部）。
- 面板显示上次运行时间、当前已选节点、最近测速结果和错误信息。
- 保存或切换为自动后立即执行一次，之后按设置间隔周期检查。
- 保存/切换自动时会持久化到 `data/peer-auto.json`，重启后继续生效。

**手动管理**

- 手动添加的自定义 Peer 和从 publicpeers 拉取的动态 Peer 都进入同一个候选列表。
- 候选 Peer 列表会持久化保存，刷新页面后仍会保留来源、勾选状态和测速结果。
- 勾选列表中的节点后点击保存，勾选项会作为当前 Yggdrasil Peers，并尝试热加载到当前节点。
- 点击 `测速排序` 会按队列逐个测试候选节点，显示当前第几个；每测完一个就移动到已测区域，已测节点按延迟从低到高持续重排。
- 自动测速只比较 `tcp`、`tls`、`ws`、`wss` 这类可 TCP 拨号的 Peer，`quic` 节点仍可手动加入。

## 本地运行

整机接入需要容器有权限在宿主网络命名空间创建 TUN 设备。推荐使用 rootful Docker：

```bash
docker compose up --build
```

管理页面位于 `http://127.0.0.1:8080`。

默认的 `compose.yml` 使用 `network_mode: host` 和 `privileged: true`，因此 Yggdrasil TUN 接口应创建在宿主机上。这种模式更接近 Tailscale 的“这台机器接入网络”：其他 Yggdrasil 设备可以访问宿主机上真实监听的 TCP/UDP 服务，不需要逐条创建发布规则。发布规则仍可用于把某个容器或局域网目标服务映射到节点 IPv6 的指定端口。

如果使用 rootless Podman 或受限容器运行时，`network_mode: host` 可能仍然无法授予创建宿主机 `ygg0` 的权限。可以用下面的命令确认：

```bash
ip link show ygg0
```

如果宿主机没有 `ygg0`，说明当前运行时仍把 TUN 创建限制在容器内，或拒绝了 TUN 创建。此时需要改用 rootful Docker/宿主机 systemd 服务运行 Yggdrasil，或者继续使用发布规则模式。

只测试管理服务而不启动 Yggdrasil：

```bash
go run ./cmd/yggdrasil-ui --yggdrasil-script='' --data-dir=/tmp/yggdrasil-ui
```

## LazyCat 构建

LPK manifest 参考 Tailscale LazyCat App 的内核网络模式：服务使用 `network_mode: host` 和 `netadmin: true`，应用入口转发到 `host.lzcapp:8080`。构建覆盖配置会挂载 `/dev/net/tun`，并授予 `NET_ADMIN`、`NET_RAW`。

```bash
lzc-cli project lint
lzc-cli project release -o dist-lpk/yggdrasil-ui.lpk
```

## 当前限制

- 整机接入依赖 host network、TUN 设备和网络管理权限；如果运行时不允许创建宿主机 TUN，则仍是容器内 Yggdrasil 节点，只能通过发布规则暴露服务
- 发布规则仅支持 TCP
- 一个应用实例对应一个 Yggdrasil 身份
- 使用容器隔离模式时，发布规则目标必须能从应用容器网络直接访问
- 中继 Peer 会尝试热加载；如果当前 Yggdrasil admin socket 或 `yggdrasilctl` 不可用，需要重启应用加载新配置
- 编辑规则会导致其累计计数器归零，监控曲线出现一次回落（属于预期行为）
