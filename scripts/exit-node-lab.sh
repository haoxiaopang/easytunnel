#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LAB_DIR=${LAB_DIR:-"$ROOT_DIR/.tmp/exit-node-lab"}
BIN_PATH=${BIN_PATH:-"$ROOT_DIR/bin/easytunnel"}

BRIDGE_NAME=${BRIDGE_NAME:-etexitbr0}
BRIDGE_ADDR=${BRIDGE_ADDR:-172.30.0.1/24}
HOST_IP=${HOST_IP:-172.30.0.1}
NS_A=${NS_A:-etexit-a}
NS_B=${NS_B:-etexit-b}
VETH_A_HOST=${VETH_A_HOST:-etxa-host}
VETH_A_NS=${VETH_A_NS:-etxa-ns}
VETH_B_HOST=${VETH_B_HOST:-etxb-host}
VETH_B_NS=${VETH_B_NS:-etxb-ns}

SERVER_PORT=${SERVER_PORT:-19443}
RELAY_PORT=${RELAY_PORT:-52820}
RELAY_INTERFACE=${RELAY_INTERFACE:-etexitrelay0}
KEEP_LAB=${KEEP_LAB:-0}

SERVER_PID=""
AGENT_A_PID=""
AGENT_B_PID=""

log() {
  printf '[exit-node-lab] %s\n' "$*"
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || {
    printf 'missing required command: %s\n' "$1" >&2
    exit 1
  }
}

cleanup() {
  set +e

  if [[ -n "$AGENT_A_PID" ]]; then kill "$AGENT_A_PID" >/dev/null 2>&1; fi
  if [[ -n "$AGENT_B_PID" ]]; then kill "$AGENT_B_PID" >/dev/null 2>&1; fi
  if [[ -n "$SERVER_PID" ]]; then kill "$SERVER_PID" >/dev/null 2>&1; fi

  ip netns del "$NS_A" >/dev/null 2>&1
  ip netns del "$NS_B" >/dev/null 2>&1
  ip link del "$BRIDGE_NAME" >/dev/null 2>&1

  if [[ "$KEEP_LAB" != "1" ]]; then
    rm -rf "$LAB_DIR"
  else
    log "保留实验目录: $LAB_DIR"
  fi
}

on_exit() {
  local exit_code=$?
  if [[ $exit_code -ne 0 ]]; then
    log "脚本失败，输出最近日志"
    for file in "$LAB_DIR"/*.log; do
      [[ -f "$file" ]] || continue
      log "==== $(basename "$file") ===="
      tail -n 50 "$file" || true
    done
  fi
  cleanup
  exit $exit_code
}

trap on_exit EXIT

if [[ "${1:-}" == "--keep" ]]; then
  KEEP_LAB=1
fi

if [[ $(id -u) -ne 0 ]]; then
  printf 'this script must run as root\n' >&2
  exit 1
fi

require_cmd ip
require_cmd ping
require_cmd sed
require_cmd grep
require_cmd iptables

if [[ ! -x "$BIN_PATH" ]]; then
  printf 'missing executable binary: %s\n' "$BIN_PATH" >&2
  printf 'build it first, for example: go build -o %s ./cmd/easytunnel\n' "$BIN_PATH" >&2
  exit 1
fi

write_server_config() {
  cat >"$LAB_DIR/server.yaml" <<EOF
listen_address: "0.0.0.0:${SERVER_PORT}"
database_path: "$LAB_DIR/easytunnel.db"
network_cidr: "10.10.0.0/24"
relay_interface_name: "$RELAY_INTERFACE"
relay_endpoint: "${HOST_IP}:${RELAY_PORT}"
relay_public_key: ""
relay_private_key_path: "$LAB_DIR/relay.key"
relay_virtual_ip: "10.10.0.1"
bootstrap_tokens:
  - "token-node-a"
  - "token-node-b"
heartbeat_interval: 5s
heartbeat_timeout: 12s
EOF
}

write_client_config() {
  local node_name=$1
  local bootstrap_token=$2
  local role=$3
  local preferred_exit_node=$4
  local file_path=$5
  local state_path=$6
  local key_path=$7

  cat >"$file_path" <<EOF
control_url: "http://${HOST_IP}:${SERVER_PORT}"
node_name: "$node_name"
platform: "linux"
role: "$role"
state_path: "$state_path"
private_key_path: "$key_path"
bootstrap_token: "$bootstrap_token"
preferred_exit_node: "$preferred_exit_node"
dns_mode: "local"
EOF
}

create_namespace() {
  local ns_name=$1
  local host_if=$2
  local ns_if=$3
  local ns_addr=$4

  ip netns add "$ns_name"
  ip link add "$host_if" type veth peer name "$ns_if"
  ip link set "$ns_if" netns "$ns_name"

  ip link set "$host_if" master "$BRIDGE_NAME"
  ip link set "$host_if" up

  ip -n "$ns_name" link set lo up
  ip -n "$ns_name" addr add "$ns_addr" dev "$ns_if"
  ip -n "$ns_name" link set "$ns_if" up
  ip -n "$ns_name" route add default via "$HOST_IP"
}

wait_for_tcp() {
  local host=$1
  local port=$2

  for _ in $(seq 1 40); do
    if bash -c "exec 3<>/dev/tcp/${host}/${port}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

wait_for_file_value() {
  local file_path=$1
  local json_key=$2

  for _ in $(seq 1 60); do
    if [[ -f "$file_path" ]]; then
      local value
      value=$(grep -m1 '"'"$json_key"'"' "$file_path" | sed -E 's/.*: *"?([^",}]+)"?.*/\1/' || true)
      if [[ -n "$value" && "$value" != "null" ]]; then
        printf '%s\n' "$value"
        return 0
      fi
    fi
    sleep 0.5
  done
  return 1
}

wait_for_ping() {
  local ns_name=$1
  local target_ip=$2

  for _ in $(seq 1 30); do
    if ip netns exec "$ns_name" ping -c 1 -W 1 "$target_ip" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

wait_for_command_match() {
  local ns_name=$1
  local command_text=$2
  local pattern=$3

  for _ in $(seq 1 40); do
    if ip netns exec "$ns_name" bash -lc "$command_text" | grep -Eq "$pattern"; then
      return 0
    fi
    sleep 1
  done
  return 1
}

log "清理旧实验资源"
ip netns del "$NS_A" >/dev/null 2>&1 || true
ip netns del "$NS_B" >/dev/null 2>&1 || true
ip link del "$BRIDGE_NAME" >/dev/null 2>&1 || true
rm -rf "$LAB_DIR"
mkdir -p "$LAB_DIR" "$ROOT_DIR/bin"

log "写入临时配置到 $LAB_DIR"
write_server_config
write_client_config "node-a" "token-node-a" "client" "node-b" "$LAB_DIR/client-a.yaml" "$LAB_DIR/node-a-state.json" "$LAB_DIR/node-a.key"
write_client_config "node-b" "token-node-b" "exit" "" "$LAB_DIR/client-b.yaml" "$LAB_DIR/node-b-state.json" "$LAB_DIR/node-b.key"

log "创建 host bridge 和两个 client namespace"
ip link add "$BRIDGE_NAME" type bridge
ip addr add "$BRIDGE_ADDR" dev "$BRIDGE_NAME"
ip link set "$BRIDGE_NAME" up

create_namespace "$NS_A" "$VETH_A_HOST" "$VETH_A_NS" "172.30.0.11/24"
create_namespace "$NS_B" "$VETH_B_HOST" "$VETH_B_NS" "172.30.0.12/24"

log "启动 server"
"$BIN_PATH" server -config "$LAB_DIR/server.yaml" >"$LAB_DIR/server.log" 2>&1 &
SERVER_PID=$!

wait_for_tcp 127.0.0.1 "$SERVER_PORT" || {
  log "server 未能在预期时间内启动"
  exit 1
}

log "启动 exit node-b"
ip netns exec "$NS_B" "$BIN_PATH" agent up -config "$LAB_DIR/client-b.yaml" >"$LAB_DIR/client-b.log" 2>&1 &
AGENT_B_PID=$!

NODE_B_ID=$(wait_for_file_value "$LAB_DIR/node-b-state.json" node_id) || {
  log "node-b 未能写出 node_id"
  exit 1
}
NODE_B_IP=$(wait_for_file_value "$LAB_DIR/node-b-state.json" virtual_ip) || {
  log "node-b 未能写出 virtual_ip"
  exit 1
}

log "启动 client node-a，并将 node-b 作为 preferred_exit_node"
ip netns exec "$NS_A" "$BIN_PATH" agent up -config "$LAB_DIR/client-a.yaml" >"$LAB_DIR/client-a.log" 2>&1 &
AGENT_A_PID=$!

NODE_A_ID=$(wait_for_file_value "$LAB_DIR/node-a-state.json" node_id) || {
  log "node-a 未能写出 node_id"
  exit 1
}
NODE_A_IP=$(wait_for_file_value "$LAB_DIR/node-a-state.json" virtual_ip) || {
  log "node-a 未能写出 virtual_ip"
  exit 1
}

log "等待 overlay 建立: node-a=${NODE_A_IP}, node-b=${NODE_B_IP}"
wait_for_ping "$NS_A" "$NODE_B_IP" || {
  log "node-a 无法 ping 通 node-b"
  exit 1
}

SELECTED_EXIT=$(wait_for_file_value "$LAB_DIR/node-a-state.json" selected_exit_node_id) || {
  log "node-a 未能写出 selected_exit_node_id"
  exit 1
}
if [[ "$SELECTED_EXIT" != "$NODE_B_ID" ]]; then
  log "selected_exit_node_id 与 node-b node_id 不匹配: got=${SELECTED_EXIT} want=${NODE_B_ID}"
  exit 1
fi

log "验证 node-a 的公网目的流量已经默认走 easytunnel0"
wait_for_command_match "$NS_A" "ip route get 8.8.8.8" 'dev easytunnel0' || {
  log "node-a 到公网地址的路由未切到 easytunnel0"
  exit 1
}

log "验证 node-a 到 relay 公网地址仍保留物理路由"
wait_for_command_match "$NS_A" "ip route get ${HOST_IP}" "dev ${VETH_A_NS}|via ${HOST_IP}" || {
  log "node-a 到 relay 公网地址的物理保底路由不存在"
  exit 1
}

log "验证 node-b 已开启 IPv4 forwarding"
wait_for_command_match "$NS_B" "cat /proc/sys/net/ipv4/ip_forward" '^1$' || {
  log "node-b 未开启 ip_forward"
  exit 1
}

log "验证 node-b 已写入 MASQUERADE 规则"
wait_for_command_match "$NS_B" "iptables -t nat -S POSTROUTING" '10\.10\.0\.0/24.*MASQUERADE' || {
  log "node-b 未检测到覆盖网 MASQUERADE 规则"
  exit 1
}

log "出口节点最小状态验证成功"
log "node-a id=${NODE_A_ID} ip=${NODE_A_IP}"
log "node-b id=${NODE_B_ID} ip=${NODE_B_IP}"
log "server log: $LAB_DIR/server.log"
log "client-a log: $LAB_DIR/client-a.log"
log "client-b log: $LAB_DIR/client-b.log"

if [[ "$KEEP_LAB" == "1" ]]; then
  log "实验环境将保留，按 Ctrl+C 后清理；你可以继续检查 route、iptables 和状态文件"
  while true; do sleep 3600; done
fi