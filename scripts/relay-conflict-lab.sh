#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LAB_DIR=${LAB_DIR:-"$ROOT_DIR/.tmp/relay-conflict-lab"}
BIN_PATH=${BIN_PATH:-"$ROOT_DIR/bin/easytunnel"}

BRIDGE_NAME=${BRIDGE_NAME:-etconfbr0}
BRIDGE_ADDR=${BRIDGE_ADDR:-172.31.0.1/24}
HOST_IP=${HOST_IP:-172.31.0.1}
NS_A=${NS_A:-etconf-a}
NS_B=${NS_B:-etconf-b}
NS_C=${NS_C:-etconf-c}
NS_D=${NS_D:-etconf-d}
VETH_A_HOST=${VETH_A_HOST:-etcfa-host}
VETH_A_NS=${VETH_A_NS:-etcfa-ns}
VETH_B_HOST=${VETH_B_HOST:-etcfb-host}
VETH_B_NS=${VETH_B_NS:-etcfb-ns}
VETH_C_HOST=${VETH_C_HOST:-etcfc-host}
VETH_C_NS=${VETH_C_NS:-etcfc-ns}
VETH_D_HOST=${VETH_D_HOST:-etcfd-host}
VETH_D_NS=${VETH_D_NS:-etcfd-ns}

SERVER_PORT=${SERVER_PORT:-19453}
RELAY_PORT=${RELAY_PORT:-52830}
RELAY_INTERFACE=${RELAY_INTERFACE:-etconfrelay0}
KEEP_LAB=${KEEP_LAB:-0}

SERVER_PID=""
AGENT_A_PID=""
AGENT_B_PID=""
AGENT_C_PID=""
AGENT_D_PID=""

log() {
  printf '[relay-conflict-lab] %s\n' "$*"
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
  if [[ -n "$AGENT_C_PID" ]]; then kill "$AGENT_C_PID" >/dev/null 2>&1; fi
  if [[ -n "$AGENT_D_PID" ]]; then kill "$AGENT_D_PID" >/dev/null 2>&1; fi
  if [[ -n "$SERVER_PID" ]]; then kill "$SERVER_PID" >/dev/null 2>&1; fi

  ip netns del "$NS_A" >/dev/null 2>&1
  ip netns del "$NS_B" >/dev/null 2>&1
  ip netns del "$NS_C" >/dev/null 2>&1
  ip netns del "$NS_D" >/dev/null 2>&1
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
require_cmd curl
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
  - "token-node-b"
  - "token-node-c"
  - "token-node-d"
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

wait_for_http_response() {
  local url=$1
  local expected=$2

  for _ in $(seq 1 30); do
    local response
    response=$(curl -fsS --max-time 2 "$url" 2>/dev/null || true)
    if [[ "$response" == *"$expected"* ]]; then
      return 0
    fi
    sleep 1
  done
  return 1
}

table_for_ip() {
  local ip=$1
  printf '%d\n' "$((20000 + ${ip##*.}))"
}

assert_no_policy_table() {
  local table_id=$1
  if ip rule show | grep -Eq "lookup ${table_id}( |$)"; then
    ip rule show || true
    log "检测到残留 relay policy rule: table=${table_id}"
    exit 1
  fi
  local route_output
  route_output=$(ip route show table "$table_id" 2>/dev/null || true)
  if [[ -n "$route_output" ]]; then
    printf '%s\n' "$route_output"
    log "检测到残留 relay table route: table=${table_id}"
    exit 1
  fi
}

restart_server() {
  if [[ -n "$SERVER_PID" ]]; then
    kill "$SERVER_PID" >/dev/null 2>&1 || true
    wait "$SERVER_PID" 2>/dev/null || true
    SERVER_PID=""
  fi
  "$BIN_PATH" server -config "$LAB_DIR/server.yaml" >"$LAB_DIR/server.log" 2>&1 &
  SERVER_PID=$!
  wait_for_tcp 127.0.0.1 "$SERVER_PORT" || {
    log "server 未能在预期时间内启动"
    exit 1
  }
}

log "清理旧实验资源"
ip netns del "$NS_A" >/dev/null 2>&1 || true
ip netns del "$NS_B" >/dev/null 2>&1 || true
ip netns del "$NS_C" >/dev/null 2>&1 || true
ip netns del "$NS_D" >/dev/null 2>&1 || true
ip link del "$BRIDGE_NAME" >/dev/null 2>&1 || true
rm -rf "$LAB_DIR"
mkdir -p "$LAB_DIR" "$ROOT_DIR/bin"

log "写入临时配置到 $LAB_DIR"
write_server_config
write_client_config "node-a" "token-node-a" "client" "node-b" "$LAB_DIR/client-a.yaml" "$LAB_DIR/node-a-state.json" "$LAB_DIR/node-a.key"
write_client_config "node-b" "token-node-b" "exit" "" "$LAB_DIR/client-b.yaml" "$LAB_DIR/node-b-state.json" "$LAB_DIR/node-b.key"
write_client_config "node-c" "token-node-c" "exit" "" "$LAB_DIR/client-c.yaml" "$LAB_DIR/node-c-state.json" "$LAB_DIR/node-c.key"
write_client_config "node-d" "token-node-d" "client" "" "$LAB_DIR/client-d.yaml" "$LAB_DIR/node-d-state.json" "$LAB_DIR/node-d.key"

log "创建 host bridge 与四个 namespace"
ip link add "$BRIDGE_NAME" type bridge
ip addr add "$BRIDGE_ADDR" dev "$BRIDGE_NAME"
ip link set "$BRIDGE_NAME" up

create_namespace "$NS_A" "$VETH_A_HOST" "$VETH_A_NS" "172.31.0.11/24"
create_namespace "$NS_B" "$VETH_B_HOST" "$VETH_B_NS" "172.31.0.12/24"
create_namespace "$NS_C" "$VETH_C_HOST" "$VETH_C_NS" "172.31.0.13/24"
create_namespace "$NS_D" "$VETH_D_HOST" "$VETH_D_NS" "172.31.0.14/24"

log "启动 server"
restart_server

log "顺序启动两个 exit 节点和两个 client"
ip netns exec "$NS_B" "$BIN_PATH" agent up -config "$LAB_DIR/client-b.yaml" >"$LAB_DIR/client-b.log" 2>&1 &
AGENT_B_PID=$!
NODE_B_ID=$(wait_for_file_value "$LAB_DIR/node-b-state.json" node_id) || { log "node-b 未能写出 node_id"; exit 1; }
NODE_B_IP=$(wait_for_file_value "$LAB_DIR/node-b-state.json" virtual_ip) || { log "node-b 未能写出 virtual_ip"; exit 1; }

ip netns exec "$NS_C" "$BIN_PATH" agent up -config "$LAB_DIR/client-c.yaml" >"$LAB_DIR/client-c.log" 2>&1 &
AGENT_C_PID=$!
NODE_C_ID=$(wait_for_file_value "$LAB_DIR/node-c-state.json" node_id) || { log "node-c 未能写出 node_id"; exit 1; }
NODE_C_IP=$(wait_for_file_value "$LAB_DIR/node-c-state.json" virtual_ip) || { log "node-c 未能写出 virtual_ip"; exit 1; }

ip netns exec "$NS_A" "$BIN_PATH" agent up -config "$LAB_DIR/client-a.yaml" >"$LAB_DIR/client-a.log" 2>&1 &
AGENT_A_PID=$!
NODE_A_ID=$(wait_for_file_value "$LAB_DIR/node-a-state.json" node_id) || { log "node-a 未能写出 node_id"; exit 1; }
NODE_A_IP=$(wait_for_file_value "$LAB_DIR/node-a-state.json" virtual_ip) || { log "node-a 未能写出 virtual_ip"; exit 1; }

ip netns exec "$NS_D" "$BIN_PATH" agent up -config "$LAB_DIR/client-d.yaml" >"$LAB_DIR/client-d.log" 2>&1 &
AGENT_D_PID=$!
NODE_D_ID=$(wait_for_file_value "$LAB_DIR/node-d-state.json" node_id) || { log "node-d 未能写出 node_id"; exit 1; }
NODE_D_IP=$(wait_for_file_value "$LAB_DIR/node-d-state.json" virtual_ip) || { log "node-d 未能写出 virtual_ip"; exit 1; }

log "等待 overlay 建立"
wait_for_ping "$NS_A" "$NODE_B_IP" || { log "node-a 无法 ping 通 node-b"; exit 1; }
wait_for_ping "$NS_A" "$NODE_C_IP" || { log "node-a 无法 ping 通 node-c"; exit 1; }
wait_for_ping "$NS_D" "$NODE_B_IP" || { log "node-d 无法 ping 通 node-b"; exit 1; }

SELECTED_EXIT=$(wait_for_file_value "$LAB_DIR/node-a-state.json" selected_exit_node_id) || {
  log "node-a 未能写出 selected_exit_node_id"
  exit 1
}
if [[ "$SELECTED_EXIT" != "$NODE_B_ID" ]]; then
  log "selected_exit_node_id 与 node-b node_id 不匹配: got=${SELECTED_EXIT} want=${NODE_B_ID}"
  exit 1
fi

log "停止 server 并向数据库注入冲突出口选择"
kill "$SERVER_PID" >/dev/null 2>&1 || true
wait "$SERVER_PID" 2>/dev/null || true
SERVER_PID=""

python3 - "$LAB_DIR/easytunnel.db" "$NODE_D_ID" "$NODE_C_ID" <<'PY'
import sqlite3
import sys
import time

db_path, client_node_id, exit_node_id = sys.argv[1:4]
conn = sqlite3.connect(db_path)
cur = conn.cursor()
version = int(cur.execute("SELECT value FROM metadata WHERE key='config_version'").fetchone()[0]) + 1
now = int(time.time())
cur.execute(
    """
    INSERT INTO exit_node_selections(client_node_id, exit_node_id, enabled, updated_at)
    VALUES (?, ?, 1, ?)
    ON CONFLICT(client_node_id) DO UPDATE SET exit_node_id = excluded.exit_node_id, enabled = excluded.enabled, updated_at = excluded.updated_at
    """,
    (client_node_id, exit_node_id, now),
)
cur.execute("UPDATE metadata SET value = ? WHERE key='config_version'", (str(version),))
conn.commit()
conn.close()
PY

log "重启 server，验证 relay 能以安全基线启动"
restart_server

wait_for_http_response "http://127.0.0.1:${SERVER_PORT}/health" '"status":"ok"' || {
  log "server 健康检查未通过"
  exit 1
}

log "验证 relay 接口仍然存在"
ip addr show dev "$RELAY_INTERFACE" | grep -Eq '10\.10\.0\.1/' || {
  ip addr show dev "$RELAY_INTERFACE" || true
  log "relay 接口未处于预期安全基线状态"
  exit 1
}

log "验证冲突后已清理 exit 策略路由"
TABLE_A=$(table_for_ip "$NODE_A_IP")
TABLE_D=$(table_for_ip "$NODE_D_IP")
assert_no_policy_table "$TABLE_A"
assert_no_policy_table "$TABLE_D"

log "验证客户端仍可到达 relay 覆盖网地址"
wait_for_ping "$NS_A" "10.10.0.1" || {
  log "node-a 无法 ping 通 relay 覆盖网地址"
  exit 1
}
wait_for_ping "$NS_D" "10.10.0.1" || {
  log "node-d 无法 ping 通 relay 覆盖网地址"
  exit 1
}

log "relay 冲突注入验证成功"
log "node-a id=${NODE_A_ID} ip=${NODE_A_IP}"
log "node-b id=${NODE_B_ID} ip=${NODE_B_IP}"
log "node-c id=${NODE_C_ID} ip=${NODE_C_IP}"
log "node-d id=${NODE_D_ID} ip=${NODE_D_IP}"
log "server log: $LAB_DIR/server.log"
log "client-a log: $LAB_DIR/client-a.log"
log "client-b log: $LAB_DIR/client-b.log"
log "client-c log: $LAB_DIR/client-c.log"
log "client-d log: $LAB_DIR/client-d.log"