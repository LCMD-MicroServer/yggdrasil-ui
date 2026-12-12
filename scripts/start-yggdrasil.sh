#!/bin/sh
set -eu

data_dir=${YGGDRASIL_DATA_DIR:-/var/lib/yggdrasil}
run_dir=${YGGDRASIL_RUN_DIR:-/run/yggdrasil}
config="$data_dir/yggdrasil.conf"
mkdir -p "$data_dir" "$run_dir"
rm -f "$run_dir/address.txt" "$run_dir/admin.sock"
printf '%s\n' '正在启动 Yggdrasil 节点' > "$run_dir/status"

# 组播发现默认是开的（MulticastInterfaces = [{Regex: ".*", Beacon: true, Listen: true}]），
# 而这会为**每一个网络接口**开一个 TLS 监听端口（随机端口）并在其上发组播信标。
# LazyCat 宿主机上有几百个 docker/lzc 网桥接口，默认配置就会开出几百个监听端口，
# 既浪费 fd/内存又白占端口空间；本应用靠显式 Peers 建网，不需要接口级发现，
# 因此默认关闭。需要局域网自动发现时设 YGGDRASIL_MULTICAST=1。
multicast=${YGGDRASIL_MULTICAST:-0}

if [ ! -s "$config" ]; then
  peers=${YGGDRASIL_PEERS:-tls://s2.i2pd.xyz:39575,tls://ygg-hel-1.wgos.org:45171}
  peers_json=$(printf '%s' "$peers" | jq -Rc 'split(",") | map(select(length > 0))')
  yggdrasil -genconf -json | jq --argjson peers "$peers_json" \
    '.Peers = $peers | .AdminListen = "unix:///run/yggdrasil/admin.sock" | .IfName = "ygg0"' > "$config"
  chmod 0600 "$config"
fi

# 已存在的配置也要收敛一次（老版本安装生成的配置里这个键是打开的）。
if [ "$multicast" != "1" ] && [ -s "$config" ]; then
  if jq -e '(.MulticastInterfaces // []) | length > 0' "$config" >/dev/null 2>&1; then
    if jq '.MulticastInterfaces = []' "$config" > "$config.tmp" 2>/dev/null; then
      mv "$config.tmp" "$config"
    else
      rm -f "$config.tmp"
    fi
  fi
fi

# ── 同类实例发现（NodeInfo 自报身份） ───────────────────────────────────────
# 每个节点把身份写进 NodeInfo，对端可以用 admin API 的 gettree + getnodeinfo
# 读出来，从而发现"同样装了本应用的设备"。peer 字段给对端一个可直接拨号的
# yggdrasil peering 地址（同局域网 / 懒猫 fabric ULA / 公网地址）。
peer_port=${YGGDRASIL_PEER_PORT:-12345}

# 选一个同网段可达的地址：优先懒猫 fabric ULA(fc03:) → 其它全局 IPv6 → 局域网 IPv4
pick_addr() {
  ip -6 -o addr show scope global 2>/dev/null | awk '$4 ~ /^fc03:/ {sub(/\/.*/,"",$4); print $4; exit}'
}
adv_addr=$(pick_addr)
[ -n "$adv_addr" ] || adv_addr=$(ip -6 -o addr show scope global 2>/dev/null | awk '{sub(/\/.*/,"",$4); print $4; exit}')
[ -n "$adv_addr" ] || adv_addr=$(ip -4 -o addr show scope global 2>/dev/null | awk '{sub(/\/.*/,"",$4); print $4; exit}')

if [ -n "$adv_addr" ]; then
  case "$adv_addr" in
    *:*) peer_uri="tls://[$adv_addr]:$peer_port" ;;
    *)   peer_uri="tls://$adv_addr:$peer_port" ;;
  esac
else
  peer_uri=""
fi

if [ -n "${YGGDRASIL_NODE_NAME:-}" ]; then
  node_name=$YGGDRASIL_NODE_NAME
else
  node_name=$(hc info 2>/dev/null | awk '/^name:/ {print $2; exit}')
  [ -n "$node_name" ] || node_name=$(hostname 2>/dev/null | sed 's/^cloud\.lazycat\.app\.//; s/-publisher.*$//')
  [ -n "$node_name" ] || node_name=yggdrasil-ui
fi

if [ -s "$config" ]; then
  if jq --arg name "$node_name" --arg peer "$peer_uri" --arg port "$peer_port" \
      '.NodeInfo = {name: $name, "yggdrasil-ui": true, jumper: true}
         + (if $peer != "" then {peer: $peer} else {} end)
       | .Listen = ["tls://[::]:" + $port]' "$config" > "$config.tmp" 2>/dev/null; then
    mv "$config.tmp" "$config"
  else
    rm -f "$config.tmp"
  fi
fi

yggdrasil -useconffile "$config" &
pid=$!
monitor_pid=
cleanup() {
  [ -z "$monitor_pid" ] || kill "$monitor_pid" 2>/dev/null || true
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
}
trap cleanup INT TERM EXIT

(
  printf '%s\n' '正在等待 Yggdrasil IPv6 地址' > "$run_dir/status"
  while kill -0 "$pid" 2>/dev/null; do
    address=$(ip -6 -o addr show dev ygg0 scope global 2>/dev/null | awk 'NR == 1 { sub(/\/.*/, "", $4); print $4 }')
    if [ -n "$address" ]; then
      printf '%s\n' "$address" > "$run_dir/address.txt"
      break
    fi
    sleep 1
  done
  while kill -0 "$pid" 2>/dev/null; do
    if yggdrasilctl -endpoint=unix:///run/yggdrasil/admin.sock getPeers 2>/dev/null | grep -qE 'Up|up|URI'; then
      printf '%s\n' 'Yggdrasil 节点已连接' > "$run_dir/status"
      exit 0
    fi
    sleep 2
  done
) &
monitor_pid=$!

wait "$pid"

