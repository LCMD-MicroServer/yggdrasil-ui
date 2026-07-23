#!/bin/sh
set -eu

data_dir=${YGGDRASIL_DATA_DIR:-/var/lib/yggdrasil}
run_dir=${YGGDRASIL_RUN_DIR:-/run/yggdrasil}
config="$data_dir/yggdrasil.conf"
mkdir -p "$data_dir" "$run_dir"
rm -f "$run_dir/address.txt" "$run_dir/admin.sock"
printf '%s\n' '正在启动 Yggdrasil 节点' > "$run_dir/status"

if [ ! -s "$config" ]; then
  peers=${YGGDRASIL_PEERS:-tls://s2.i2pd.xyz:39575,tls://ygg-hel-1.wgos.org:45171}
  peers_json=$(printf '%s' "$peers" | jq -Rc 'split(",") | map(select(length > 0))')
  yggdrasil -genconf -json | jq --argjson peers "$peers_json" \
    '.Peers = $peers | .AdminListen = "unix:///run/yggdrasil/admin.sock" | .IfName = "ygg0"' > "$config"
  chmod 0600 "$config"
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

