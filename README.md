# Yggdrasil Host Access

把宿主机接入 Yggdrasil 网络，并提供一个 Web 管理界面。启动后宿主机会获得一个持久化的 Yggdrasil IPv6 地址，其他 Yggdrasil 设备可以直接访问 `[节点 IPv6]:端口`。

## 功能

- 持久化 Yggdrasil 身份和 IPv6 地址
- host network 整机接入，支持 TCP 发布规则
- 中继 Peer 自动/手动管理，带切换失败回滚
- 内置 yggdrasil-jumper，默认开启直连加速
- 同类实例发现，可选用对端 Peer 自动直连
- 节点、规则、Peer、整机网卡和事件监控
- LazyCat LPK V2 打包，镜像从远程仓库引用

## 快速开始

### Docker

```bash
docker compose up --build
```

打开 `http://127.0.0.1:38080`。需要 rootful Docker，容器使用 host network 并创建 `/dev/net/tun`。

### LazyCat 微服

```bash
lzc-cli project lint
lzc-cli project release -o dist-lpk/yggdrasil-ui.lpk
```

LPK 不内嵌镜像，安装前需要确保 `lzc-manifest.yml` 中声明的镜像已发布到仓库。

## 基本使用

- 顶部显示节点 IPv6 和连接状态；`运行中` 表示发布规则已监听。
- 「发布规则」把宿主机或局域网 TCP 服务映射到节点 IPv6 的指定端口。
- 「直连加速」默认开启，在已有 Yggdrasil 会话上尝试打洞建立公网直连。
- 「监控」页查看流量、连接、Peer 和事件；指标与事件会持久化保存。

管理接口默认禁止转发到 `localhost`、`127.0.0.1` 和 `::1`，避免绕过 LazyCat 鉴权。发布到 Yggdrasil 的服务不会自动获得鉴权保护。

## 文档

- [文档索引](docs/README.md)
- [监控与流量口径](docs/monitoring.md)
- [直连加速](docs/direct-acceleration.md)
- [同类实例发现](docs/discovery.md)
- [中继选择与切换保护](docs/peers.md)
- [部署与运行](docs/deployment.md)
- [LPK V2 打包与收录规则](docs/lpk-v2.md)

## 许可

本应用为 MIT。`jumper/` 目录是上游 yggdrasil-jumper v0.4.1，使用 GPL-3.0，作为独立进程与主程序共存。
