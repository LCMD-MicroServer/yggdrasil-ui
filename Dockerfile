# yggdrasil-jumper：源码随仓库分发在 jumper/ 目录。这里用 Alpine 仓库自带的
# rust/cargo 编译，而不是拉取约 1GB 的 rust 官方镜像；产出的二进制与运行镜像
# 同为 musl，可以直接运行。
FROM alpine:3.22 AS jumper
RUN apk add --no-cache rust cargo
WORKDIR /jumper
COPY jumper/Cargo.toml jumper/Cargo.lock ./
COPY jumper/config.toml ./
COPY jumper/src ./src
RUN RUSTFLAGS="-C strip=symbols" cargo build --release --locked --bin yggdrasil-jumper

# 构建阶段用的 Go 镜像。go.mod 要求 go >= 1.24，这里用 1.26 工具链即可；
# （原先固定 1.24-alpine，但该标签在本机镜像加速站上长时间拉不下来）
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN CGO_ENABLED=0 go test ./... \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/yggdrasil-ui ./cmd/yggdrasil-ui

FROM alpine:3.22
# libgcc 是 Rust 标准库在 musl 上的展开运行时依赖，缺了 yggdrasil-jumper 会报
# "Error loading shared library libgcc_s.so.1" 而无法启动。
# iptables / conntrack-tools / wireguard-tools 供 jumper 的「高级配置」使用：
# 开启 wireguard（或 amneziawg）桥接时上游会检查这些命令，缺失则拒绝启动。
RUN apk add --no-cache iproute2 jq libgcc iptables conntrack-tools wireguard-tools \
    && apk add --no-cache --no-scripts yggdrasil
COPY --from=build /out/yggdrasil-ui /usr/local/bin/yggdrasil-ui
COPY --from=jumper /jumper/target/release/yggdrasil-jumper /usr/local/bin/yggdrasil-jumper
COPY scripts/start-yggdrasil.sh /usr/local/bin/start-yggdrasil
RUN chmod 0755 /usr/local/bin/start-yggdrasil
VOLUME ["/var/lib/yggdrasil-ui", "/var/lib/yggdrasil"]
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/yggdrasil-ui"]
