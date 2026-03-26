#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LAB_DIR=${LAB_DIR:-"$ROOT_DIR/.tmp/node-reregister-lab"}
BIN_PATH=${BIN_PATH:-"$ROOT_DIR/bin/easytunnel"}

BRIDGE_NAME=${BRIDGE_NAME:-etreregbr0}
BRIDGE_ADDR=${BRIDGE_ADDR:-172.33.0.1/24}
HOST_IP=${HOST_IP:-172.33.0.1}
NS_NODE=${NS_NODE:-etrereg-node}
VETH_HOST=${VETH_HOST:-etrereg-host}
VETH_NS=${VETH_NS:-etrereg-ns}

SERVER_PORT=${SERVER_PORT:-19473}
RELAY_PORT=${RELAY_PORT:-52850}
RELAY_INTERFACE=${RELAY_INTERFACE:-etreregl0}
KEEP_LAB=${KEEP_LAB:-0}

SERVER_PID=""
AGENT_PID=""

log() {
  printf '[node-reregister-lab] %s\n' "$*"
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
    log "手工清理命令: sudo ip netns del $NS_NODE; sudo ip link del $BRIDGE_NAME; sudo rm -rf $LAB_DIR"
    return
  fi

  if [[ -n "$AGENT_PID" ]]; then kill "$AGENT_PID" >/dev/null 2>&1; fi
  if [[ -n "$SERVER_PID" ]]; then kill "$SERVER_PID" >/dev/null 2>&1; fi

  ip netns del "$NS_NODE" >/dev/null 2>&1
  ip link del "$BRIDGE_NAME" >/dev/null 2>&1
  rm -rf "$LAB_DIR"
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
require_cmd sed
require_cmd grep
require_cmd python3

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

write_agent_config() {
  local node_name=$1
  local role=$2
  cat >"$LAB_DIR/client.yaml" <<EOF
control_url: "http://${HOST_IP}:${SERVER_PORT}"
node_name: "$node_name"
platform: "linux"
role: "$role"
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
  ip -n "$NS_NODE" addr add 172.33.0.10/24 dev "$VETH_NS"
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

wait_for_log_registered_node_id() {
  local log_path=$1
  for _ in $(seq 1 60); do
    if [[ -f "$log_path" ]]; then
      local value
      value=$(sed -n 's/.*node_id=\([^ ]*\) .*/\1/p' "$log_path" | tail -n 1 || true)
      if [[ -n "$value" ]]; then
        printf '%s\n' "$value"
        return 0
      fi
    fi
    sleep 0.25
  done
  return 1
}

wait_for_json_field() {
  local file_path=$1
  local json_path=$2
  local expected=$3
  for _ in $(seq 1 60); do
    if [[ -f "$file_path" ]]; then
      local value
      value=$(python3 - "$file_path" "$json_path" <<'PY'
import json
import sys

path = sys.argv[2].split('.')
with open(sys.argv[1], 'r', encoding='utf-8') as fh:
    data = json.load(fh)
value = data
for part in path:
    if not isinstance(value, dict) or part not in value:
        print('')
        raise SystemExit(0)
    value = value[part]
print('' if value is None else str(value))
PY
)
      if [[ "$value" == "$expected" ]]; then
        return 0
      fi
    fi
    sleep 0.5
  done
  return 1
}

wait_for_process_exit() {
  local pid=$1
  for _ in $(seq 1 40); do
    if ! kill -0 "$pid" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.25
  done
  return 1
}

db_query_scalar() {
  local sql=$1
  python3 - "$LAB_DIR/easytunnel.db" "$sql" <<'PY'
import sqlite3
import sys

conn = sqlite3.connect(sys.argv[1])
try:
    row = conn.execute(sys.argv[2]).fetchone()
    if row is None or row[0] is None:
        print('')
    else:
        print(row[0])
finally:
    conn.close()
PY
}

wait_for_db_scalar() {
  local sql=$1
  local expected=$2
  for _ in $(seq 1 60); do
    local value
    value=$(db_query_scalar "$sql")
    if [[ "$value" == "$expected" ]]; then
      return 0
    fi
    sleep 0.25
  done
  return 1
}

log "清理旧实验资源"
ip netns del "$NS_NODE" >/dev/null 2>&1 || true
ip link del "$VETH_HOST" >/dev/null 2>&1 || true
ip link del "$BRIDGE_NAME" >/dev/null 2>&1 || true
rm -rf "$LAB_DIR"

mkdir -p "$LAB_DIR"
write_server_config
write_agent_config "node-a-client" "client"
create_namespace

log "启动 server"
"$BIN_PATH" server -config "$LAB_DIR/server.yaml" >"$LAB_DIR/server.log" 2>&1 &
SERVER_PID=$!
wait_for_tcp 127.0.0.1 "$SERVER_PORT" || {
  log "server 未能监听 ${SERVER_PORT}"
  exit 1
}

log "第一阶段：节点以 client 身份注册"
ip netns exec "$NS_NODE" "$BIN_PATH" agent up -config "$LAB_DIR/client.yaml" >"$LAB_DIR/client-phase1.log" 2>&1 &
AGENT_PID=$!

FIRST_NODE_ID=$(wait_for_file_value "$LAB_DIR/node-state.json" node_id) || {
  log "client 阶段未写出 node_id"
  exit 1
}
wait_for_json_field "$LAB_DIR/node-state.json" registered_role client || {
  log "client 阶段未持久化 registered_role=client"
  exit 1
}

FIRST_DB_ROLE=$(db_query_scalar "SELECT role FROM nodes WHERE id = '${FIRST_NODE_ID}'")
if [[ "$FIRST_DB_ROLE" != "client" ]]; then
  log "数据库中的第一阶段角色不正确: got=${FIRST_DB_ROLE} want=client"
  exit 1
fi

log "停止第一阶段 agent，触发主动注销"
kill "$AGENT_PID" >/dev/null 2>&1 || true
wait_for_process_exit "$AGENT_PID" || {
  log "第一阶段 agent 未正常退出"
  exit 1
}
AGENT_PID=""

NODE_COUNT_AFTER_UNREGISTER=$(db_query_scalar "SELECT COUNT(*) FROM nodes")
if [[ "$NODE_COUNT_AFTER_UNREGISTER" != "0" ]]; then
  log "主动注销后数据库仍残留节点: count=${NODE_COUNT_AFTER_UNREGISTER}"
  exit 1
fi
TOKEN_STATE_AFTER_UNREGISTER=$(db_query_scalar "SELECT consumed FROM bootstrap_tokens WHERE token = 'token-node-a'")
if [[ "$TOKEN_STATE_AFTER_UNREGISTER" != "0" ]]; then
  log "主动注销后 bootstrap token 未释放: consumed=${TOKEN_STATE_AFTER_UNREGISTER}"
  exit 1
fi

log "第二阶段：修改 node_name 与 role，再次启动同一个 state/key/token"
write_agent_config "node-a-exit" "exit"
ip netns exec "$NS_NODE" "$BIN_PATH" agent up -config "$LAB_DIR/client.yaml" >"$LAB_DIR/client-phase2.log" 2>&1 &
AGENT_PID=$!

SECOND_NODE_ID=$(wait_for_file_value "$LAB_DIR/node-state.json" node_id) || {
  log "第二阶段未写出 node_id"
  exit 1
}
wait_for_json_field "$LAB_DIR/node-state.json" registered_node_name node-a-exit || {
  log "第二阶段未持久化 registered_node_name=node-a-exit"
  exit 1
}
wait_for_json_field "$LAB_DIR/node-state.json" registered_role exit || {
  log "第二阶段未持久化 registered_role=exit"
  exit 1
}
wait_for_json_field "$LAB_DIR/node-state.json" registered_advertise_exit True || {
  log "第二阶段未持久化 registered_advertise_exit=true"
  exit 1
}

wait_for_db_scalar "SELECT COUNT(*) FROM nodes" "1" || {
  TOTAL_NODE_COUNT=$(db_query_scalar "SELECT COUNT(*) FROM nodes")
  log "第二阶段数据库中的节点数不正确: got=${TOTAL_NODE_COUNT} want=1"
  exit 1
}
SECOND_NODE_ID=$(wait_for_log_registered_node_id "$LAB_DIR/client-phase2.log") || {
  log "第二阶段未能从日志提取新的 node_id"
  exit 1
}
if [[ -z "$SECOND_NODE_ID" || "$SECOND_NODE_ID" == "$FIRST_NODE_ID" ]]; then
  log "第二阶段未获得新的 node_id: first=${FIRST_NODE_ID} second=${SECOND_NODE_ID}"
  exit 1
fi
wait_for_db_scalar "SELECT name FROM nodes ORDER BY created_at DESC LIMIT 1" "node-a-exit" || {
  SECOND_DB_NAME=$(db_query_scalar "SELECT name FROM nodes ORDER BY created_at DESC LIMIT 1")
  log "第二阶段数据库中的 node_name 不正确: got=${SECOND_DB_NAME} want=node-a-exit"
  exit 1
}
wait_for_db_scalar "SELECT role FROM nodes ORDER BY created_at DESC LIMIT 1" "exit" || {
  SECOND_DB_ROLE=$(db_query_scalar "SELECT role FROM nodes ORDER BY created_at DESC LIMIT 1")
  log "第二阶段数据库中的 role 不正确: got=${SECOND_DB_ROLE} want=exit"
  exit 1
}
wait_for_db_scalar "SELECT advertise_exit_node FROM nodes ORDER BY created_at DESC LIMIT 1" "1" || {
  SECOND_DB_ADVERTISE=$(db_query_scalar "SELECT advertise_exit_node FROM nodes ORDER BY created_at DESC LIMIT 1")
  log "第二阶段数据库中的 advertise_exit_node 不正确: got=${SECOND_DB_ADVERTISE} want=1"
  exit 1
}

log "node 先注册为 client，再改为 exit 并修改 node_name 后，无需删库即可重注册验证成功"
log "first node id=${FIRST_NODE_ID}"
log "second node id=${SECOND_NODE_ID}"
log "server log: $LAB_DIR/server.log"
log "phase1 log: $LAB_DIR/client-phase1.log"
log "phase2 log: $LAB_DIR/client-phase2.log"