# LPK V2 打包与收录规则

本仓库采用 LPK V2 结构，并针对 [zerokaze420/lpk](https://github.com/zerokaze420/lpk) 的浏览器打包收录规则做了收敛。

## 文件分工

| 文件 | 作用 |
|---|---|
| `package.yml` | 静态元数据与权限：`package`、`version`、`name`、`locales`、`permissions` 等 |
| `lzc-manifest.yml` | 运行结构：`application`、`services`、路由、持久化、健康检查 |
| `lzc-build.yml` | 构建配置：`manifest`、`pkgout`、`icon`、`compose_override` |
| `icon.png` | 应用图标，PNG，小于 200 KB |
| `lzc-deploy-params.yml` | 可选安装参数；本仓库当前未使用 |

LPK V2 要求 `lzcos >= 1.5.0`、`lzc-cli >= 2.0.0`。

## lpk 收录规则

`zerokaze420/lpk` 在浏览器里只打包 `package.yml`、`lzc-manifest.yml`、图标、可选的 `content.tar` 与 `compose.override.yml`，因此：

- 必须存在 `package.yml` 和 `lzc-manifest.yml`，且 `package`、`version`、`application.subdomain` 非空。
- `manifest` 中**不能出现 `image: embed:`**；浏览器不会打包镜像。
- `lzc-build.yml` 顶层**不能出现** `buildscript`、`images`、`resource_exports`、`envs` 等字段。
- `manifest` 中不能使用 `#@build` 条件指令。
- `lzc-build.yml` 的 `manifest` 必须指向 `lzc-manifest.yml`。
- `compose_override` 允许保留，但必须是可原样提取的合法 YAML。
- `icon` 若声明，文件必须存在、为 PNG 且不超过 200 KB。
- 若使用 `contentdir`，文件数不超过 100，总大小不超过 20 MB。

因此本仓库不再内嵌镜像，`lzc-manifest.yml` 直接引用远程镜像：

```yaml
services:
  publisher:
    image: docker.io/erfu81856/yggdrasil-ui:0.3.0
```

## 权限与运行结构

`package.yml` 声明了本应用需要的权限：

- `net.internet`：拉取公共 Peer、STUN。
- `net.lan`：访问局域网 Peer。
- `net.host`：`network_mode: host`。
- `net.admin`：`netadmin: true`，用于 TUN、iptables 和路由操作。
- `compose.override`：`lzc-build.yml` 中的 `compose_override` 会挂载 `/dev/net/tun` 并添加 `NET_ADMIN`、`NET_RAW`。

`lzc-manifest.yml` 中的服务使用：

- `network_mode: host`
- `netadmin: true`
- 持久化目录 `/lzcapp/var/yggdrasil-ui`、`/lzcapp/var/yggdrasil`、`/lzcapp/var/yggdrasil-runtime`
- 管理端口 `38080`

## 构建与发布

```bash
lzc-cli project lint
lzc-cli project release -o dist-lpk/yggdrasil-ui.lpk
```

发布 LPK 前先构建并推送镜像，且 tag 必须与 `lzc-manifest.yml` 一致：

```bash
docker build -t erfu81856/yggdrasil-ui:0.3.0 .
docker push erfu81856/yggdrasil-ui:0.3.0
```

升级版本时同时修改：

1. `package.yml` 的 `version`
2. `lzc-manifest.yml` 的镜像 tag
3. 推送对应 tag 的镜像

## 镜像内容

镜像由 `Dockerfile` 构建，包含：

- Go 管理服务 `yggdrasil-ui`
- Alpine 的 `yggdrasil` 包
- 从 `jumper/` 源码编译的 `yggdrasil-jumper`
- `iptables`、`conntrack-tools`、`wireguard-tools`、`iproute2`、`jq`

`jumper/` 上游为 GPL-3.0，本应用自身为 MIT，二者以独立进程方式共存。
