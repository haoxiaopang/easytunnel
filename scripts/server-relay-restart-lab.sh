#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LAB_DIR=${LAB_DIR:-"$ROOT_DIR/.tmp/server-relay-restart-lab"}
BIN_PATH=${BIN_PATH:-"$ROOT_DIR/bin/easytunnel"}

BRIDGE_NAME=${BRIDGE_NAME:-etsrvrebr0}
BRIDGE_ADDR=${BRIDGE_ADDR:-172.34.0.1/24}
HOST_IP=${HOST_IP:-172.34.0.1}
NS_NODE=${NS_NODE:-etsrvre-node}
VETH_HOST=${VETH_HOST:-etsrvre-host}
VETH_NS=${VETH_NS:-etsrvre-ns}

SERVER_PORT=${SERVER_PORT:-19483}
RELAY_PORT=${RELAY_PORT:-52860}
RELAY_INTERFACE=${RELAY_INTERFACE:-etsrvrelay0}
KEEP_LAB=${KEEP_LAB:-0}

SERVER_PID=""
AGENT_PID=""

log() {
  printf '[server-relay-restart-lab] %s\n' "$*"
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || {
    printf 'missing required command: %s\n' "$1" >&2
    exit 1
  }
}

cleanup() {
  set +e

  if [[ "$KEEP_LAB" == "1" ]]; then
    log "保留实验现场: $LAB_DIR"
    log "保留的 namespace: $NS_NODE"
    log "保留的 bridge: $BRIDGE_NAME"
    log "手工清理命令: sudo kill $SERVER_PID $AGENT_PID; sudo ip netns del $NS_NODE; sudo ip link del $BRIDGE_NAME; sudo ip link del $RELAY_INTERFACE; sudo rm -rf $LAB_DIR"
    return
  fi

  if [[ -n "$AGENT_PID" ]]; then kill "$AGENT_PID" >/dev/null 2>&1; fi
  if [[ -n "$SERVER_PID" ]]; then kill "$SERVER_PID" >/dev/null 2>&1; fi

  ip netns del "$NS_NODE" >/dev/null 2>&1
  ip link del "$BRIDGE_NAME" >/dev/null 2>&1
  ip link del "$RELAY_INTERFACE" >/dev/null 2>&1
  rm -rf "$LAB_DIR"
}

on_exit() {
  local exit_code=$?
  if [[ $exit_code -ne 0 ]]; then
    log "脚本失败，输出最近日志"
    for file in "$LAB_DIR"/*.log; do
      [[ -f "$file" ]] || continue
      log "==== $(basename "$file") ===="
      tail -n 80 "$file" || true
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
require_cmd curl
require_cmd grep
require_cmd sed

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
heartbeat_interval: 2s
heartbeat_timeout: 6s
EOF
}

write_client_config() {
  cat >"$LAB_DIR/client.yaml" <<EOF
control_url: "http://${HOST_IP}:${SERVER_PORT}"
node_name: "node-a"
platform: "linux"
role: "client"
state_path: "$LAB_DIR/node-state.json"
private_key_path: "$LAB_DIR/node.key"
bootstrap_token: "token-node-a"
preferred_exit_node: ""
dns_mode: "local"
EOF
}

create_namespace() {
  ip netns add "$NS_NODE"
  ip link add "$VETH_HOST" type veth peer name "$VETH_NS"
  ip link set "$VETH_NS" netns "$NS_NODE"

  ip link add "$BRIDGE_NAME" type bridge
  ip addr add "$BRIDGE_ADDR" dev "$BRIDGE_NAME"
  ip link set "$BRIDGE_NAME" up
  ip link set "$VETH_HOST" master "$BRIDGE_NAME"
  ip link set "$VETH_HOST" up

  ip -n "$NS_NODE" link set lo up
  ip -n "$NS_NODE" addr add 172.34.0.10/24 dev "$VETH_NS"
  ip -n "$NS_NODE" link set "$VETH_NS" up
  ip -n "$NS_NODE" route add default via "$HOST_IP"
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

wait_for_log_match() {
  local file_path=$1
  local pattern=$2
  for _ in $(seq 1 80); do
    if [[ -f "$file_path" ]] && grep -Eq -- "$pattern" "$file_path"; then
      return 0
    fi
    sleep 0.25
  done
  return 1
}

wait_for_health() {
  for _ in $(seq 1 40); do
    if curl -fsS "http://127.0.0.1:${SERVER_PORT}/health" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

relay_link_exists() {
  ip link show dev "$RELAY_INTERFACE" >/dev/null 2>&1
}

relay_link_is_dummy() {
  ip -d link show dev "$RELAY_INTERFACE" 2>/dev/null | grep -q 'dummy'
}

wait_for_relay_link_type_not_dummy() {
  for _ in $(seq 1 40); do
    if relay_link_exists && ! relay_link_is_dummy; then
      return 0
    fi
    sleep 0.25
  done
  return 1
}

ensure_residual_relay_interface() {
  if relay_link_exists; then
    log "检测到 server 异常退出后残留的 relay 接口 ${RELAY_INTERFACE}"
    return 0
  fi
  log "未检测到残留 relay 接口，创建一个同名 dummy 接口模拟残留现场"
  ip link add "$RELAY_INTERFACE" type dummy
  ip link set "$RELAY_INTERFACE" up
}

kill_process_hard() {
  local pid=$1
  kill -9 "$pid" >/dev/null 2>&1 || true
  for _ in $(seq 1 40); do
    if ! kill -0 "$pid" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.25
  done
  return 1
}

start_server() {
  local log_file=$1
  "$BIN_PATH" server -config "$LAB_DIR/server.yaml" >"$log_file" 2>&1 &
  SERVER_PID=$!
  wait_for_tcp 127.0.0.1 "$SERVER_PORT" || {
    log "server 未能监听 ${SERVER_PORT}"
    exit 1
  }
  wait_for_health || {
    log "server health 未恢复"
    exit 1
  }
}

log "清理旧实验资源"
ip netns del "$NS_NODE" >/dev/null 2>&1 || true
ip link del "$VETH_HOST" >/dev/null 2>&1 || true
ip link del "$BRIDGE_NAME" >/dev/null 2>&1 || true
ip link del "$RELAY_INTERFACE" >/dev/null 2>&1 || true
rm -rf "$LAB_DIR"

mkdir -p "$LAB_DIR"
write_server_config
write_client_config
create_namespace

log "启动第一次 server"
start_server "$LAB_DIR/server-phase1.log"

log "启动 client，生成 relay peer 状态"
ip netns exec "$NS_NODE" "$BIN_PATH" agent up -config "$LAB_DIR/client.yaml" >"$LAB_DIR/client.log" 2>&1 &
AGENT_PID=$!

NODE_ID=$(wait_for_file_value "$LAB_DIR/node-state.json" node_id) || {
  log "client 未能写出 node_id"
  exit 1
}
wait_for_log_match "$LAB_DIR/client.log" 'agent registered: node_id=' || {
  log "client 未能完成初始注册"
  exit 1
}
if ! relay_link_exists; then
  log "第一次 server 运行后未检测到 relay 接口 ${RELAY_INTERFACE}"
  exit 1
fi

log "异常杀掉第一次 server，模拟 relay 设备残留"
kill_process_hard "$SERVER_PID" || {
  log "第一次 server 未能被 kill -9 结束"
  exit 1
}
SERVER_PID=""

ensure_residual_relay_interface

log "启动第二次 server，验证会自动清理残留 relay 接口并恢复服务"
start_server "$LAB_DIR/server-phase2.log"

wait_for_relay_link_type_not_dummy || {
  log "第二次 server 启动后 relay 接口仍是 dummy，未完成残留接口替换"
  ip -d link show dev "$RELAY_INTERFACE" || true
  exit 1
}
wait_for_log_match "$LAB_DIR/server-phase2.log" 'easytunnel server listening on' || {
  log "第二次 server 启动日志不完整"
  exit 1
}

log "重启 client，验证控制面和 relay 在重启后继续可用"
kill "$AGENT_PID" >/dev/null 2>&1 || true
AGENT_PID=""
ip netns exec "$NS_NODE" "$BIN_PATH" agent up -config "$LAB_DIR/client.yaml" >"$LAB_DIR/client-phase2.log" 2>&1 &
AGENT_PID=$!
wait_for_log_match "$LAB_DIR/client-phase2.log" "resuming existing node id=${NODE_ID}|agent registered: node_id=${NODE_ID}" || {
  log "第二次 client 启动后未恢复或复用原节点身份"
  exit 1
}

log "server relay 重启残留现场恢复验证成功"
log "node id=${NODE_ID}"
log "server phase1 log: $LAB_DIR/server-phase1.log"
log "server phase2 log: $LAB_DIR/server-phase2.log"
log "client phase1 log: $LAB_DIR/client.log"
log "client phase2 log: $LAB_DIR/client-phase2.log"