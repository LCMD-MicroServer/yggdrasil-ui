# Yggdrasil Service Publisher

在懒猫微服中运行一个持久化 Yggdrasil 节点，并将应用容器或局域网内可达的 TCP 服务发布到该节点的固定 IPv6 地址。

## 功能

- 持久化 Yggdrasil 身份和 IPv6 地址
- TCP 发布规则的创建、编辑、启停和删除
- 目标服务连通性测试
- 端口冲突检测
- 中继 Peer 查看、手动编辑、从 publicpeers 动态列表选择
- 累计连接数与流量统计
- LazyCat LPK V2 构建配置

管理服务默认禁止转发到 `localhost`、`127.0.0.1` 和 `::1`，避免绕过 LazyCat 鉴权发布管理接口。发布到 Yggdrasil 的服务不会自动获得鉴权保护，目标服务必须自行处理身份认证。

## 确认发布状态

管理页面顶部会显示节点 IPv6 和网络状态：

- 显示 IPv6 地址表示本机 Yggdrasil 地址已生成，可以作为服务发布入口。
- 显示 `Yggdrasil 节点已连接` 表示至少有 Peer 连接成功。
- 发布规则列表中显示 `运行中` 表示该端口已经监听在节点 IPv6 上。
- 顶部网络状态会在节点已连接时显示当前 Peer 的平均连接耗时。

外部访问格式为 `[节点 IPv6]:发布端口`。

## 中继选择

设置页的中继节点区域是统一候选列表：

- 手动添加的自定义 Peer 和从 `https://publicpeers.neilalexander.dev/` 拉取的动态 Peer 都进入同一个列表。
- 候选 Peer 列表会持久化保存，刷新页面后仍会保留来源、勾选状态和测速结果。
- 勾选列表中的节点后点击保存，勾选项会作为当前 Yggdrasil Peers，并尝试热加载到当前节点。
- 点击 `测速排序` 会按队列逐个测试候选节点，显示当前第几个；每测完一个就移动到已测区域，已测节点按延迟从低到高持续重排。
- 拉取 publicpeers 后可直接测速排序。自动测速只比较 `tcp`、`tls`、`ws`、`wss` 这类可 TCP 拨号的 Peer，`quic` 节点仍可手动加入。

## 本地运行

需要 `/dev/net/tun` 和 `NET_ADMIN`：

```bash
docker compose up --build
```

管理页面位于 `http://127.0.0.1:8080`。

只测试管理服务而不启动 Yggdrasil：

```bash
go run ./cmd/yggdrasil-ui --yggdrasil-script='' --data-dir=/tmp/yggdrasil-ui
```

## LazyCat 构建

```bash
lzc-cli project lint
lzc-cli project release -o dist-lpk/yggdrasil-ui.lpk
```

## 当前限制

- 仅支持 TCP
- 一个应用实例对应一个 Yggdrasil 身份
- 目标必须能从应用容器网络直接访问
- 中继 Peer 会尝试热加载；如果当前 Yggdrasil admin socket 或 `yggdrasilctl` 不可用，需要重启应用加载新配置
