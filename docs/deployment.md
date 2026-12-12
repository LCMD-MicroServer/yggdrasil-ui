# 部署与运行

## 本地运行

整机接入需要容器有权限在宿主网络命名空间创建 TUN 设备。推荐使用 rootful Docker：

```bash
docker compose up --build
```

管理页面位于 `http://127.0.0.1:38080`（管理端口可用 `--listen` 或 `LISTEN_ADDR` 改）。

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

要在本地一起调试直连加速，先编译 jumper 再用 `--jumper-binary` 指过去（默认路径是 `/usr/local/bin/yggdrasil-jumper`）：

```bash
cd jumper && cargo build --release --bin yggdrasil-jumper && cd ..
go run ./cmd/yggdrasil-ui --yggdrasil-script='' --data-dir=/tmp/yggdrasil-ui \
  --jumper-binary=./jumper/target/release/yggdrasil-jumper
```

没有装 Rust 时，可以用容器编译（无需拉取 rust 官方镜像）：

```bash
docker run --rm -v "$PWD/jumper:/src" -w /src -e CARGO_HOME=/tmp/cargo alpine:3.22 \
  sh -c 'apk add --no-cache rust cargo && cargo build --release --locked --bin yggdrasil-jumper --target-dir /tmp/target'
```

## LazyCat 构建

LPK manifest 参考 Tailscale LazyCat App 的内核网络模式：服务使用 `network_mode: host` 和 `netadmin: true`，应用入口转发到 `host.lzcapp:38080`（该端口与管理端口一致，改端口时两处要同步）。构建覆盖配置会挂载 `/dev/net/tun`，并授予 `NET_ADMIN`、`NET_RAW`。

```bash
lzc-cli project lint
lzc-cli project release -o dist-lpk/yggdrasil-ui.lpk
```

镜像不再随 LPK 内嵌，发布前需要先把镜像推到 `lzc-manifest.yml` 里声明的仓库。具体规则见 [LPK V2 打包与收录规则](lpk-v2.md)。

## 当前限制

- 整机接入依赖 host network、TUN 设备和网络管理权限；如果运行时不允许创建宿主机 TUN，则仍是容器内 Yggdrasil 节点，只能通过发布规则暴露服务
- 发布规则仅支持 TCP
- 一个应用实例对应一个 Yggdrasil 身份
- 使用容器隔离模式时，发布规则目标必须能从应用容器网络直接访问
- 中继 Peer 会尝试热加载；如果当前 Yggdrasil admin socket 或 `yggdrasilctl` 不可用，需要重启应用加载新配置
- 编辑规则会导致其累计计数器归零，监控曲线出现一次回落（属于预期行为）
- **端口占用说明**：应用本身只监听管理端口（默认 `38080`），但 Yggdrasil 默认的组播发现（`MulticastInterfaces`）会为**每一个网络接口**各开一个 TLS 监听端口。LazyCat 宿主机常有几百个 docker/lzc 网桥接口，因此会看到几百个监听端口。本应用生成的配置已默认关闭该行为（`MulticastInterfaces = []`），端口数降到 0；需要局域网自动发现时设 `YGGDRASIL_MULTICAST=1` 启动
- 直连加速需要**两端都运行**本应用（或上游 yggdrasil-jumper）；对端没装时只会失败重试，不影响原有连接
- 打洞依赖两端的 NAT 行为：地址/端口映射独立的 NAT（cone）成功率最高，对称 NAT 下可能失败；失败后按原路径继续
- Yggdrasil 网内端口（默认 `4701`）必须**两端一致**，且不与网内其它服务冲突；被占用时 jumper 会启动即退出，连续 5 次后暂停重试并在界面报错（换端口后点「启动」即可恢复）。公网侧的探测端口是内核随机分配后经 STUN 发现的，不需要（也无法）手工指定
- 只有已存在 Yggdrasil 会话的节点之间才会尝试打洞；没有会话就不做任何事
- 上游的 `wireguard` 桥接与 `yggdrasil_dpi` 模式需要在「高级配置」里自行开启，且要求镜像内具备对应工具（镜像已安装 `iptables`/`conntrack-tools`/`wireguard-tools`，但仍需宿主机内核支持 wireguard 模块）
- 本应用生成的 Yggdrasil 配置没有 `Listen` URI（`Listen: []`），因此 `quic`/`tls` peering 实际无法建立，jumper 会在日志里提示 `Transport protocol Quic is client-server only`；默认的 `tcp` 走 `addpeer` 回环桥接，不依赖 `Listen`

## 发布状态

管理页面顶部会显示节点 IPv6 和网络状态：

- 显示 IPv6 地址表示本机 Yggdrasil 地址已生成；host network 部署时，这也是宿主机的 Yggdrasil 地址。
- 显示 `Yggdrasil 节点已连接` 表示至少有 Peer 连接成功。
- 发布规则列表中显示 `运行中` 表示该端口已经监听在节点 IPv6 上。
- 顶部网络状态会在节点已连接时显示当前 Peer 的平均连接耗时。

整机接入模式下，外部访问格式为 `[节点 IPv6]:宿主机服务端口`。发布规则模式下，外部访问格式为 `[节点 IPv6]:发布端口`。
