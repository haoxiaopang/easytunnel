#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LAB_DIR=${LAB_DIR:-"$ROOT_DIR/.tmp/agent-down-lab"}
BIN_PATH=${BIN_PATH:-"$ROOT_DIR/bin/easytunnel"}

BRIDGE_NAME=${BRIDGE_NAME:-etdownbr0}
BRIDGE_ADDR=${BRIDGE_ADDR:-172.35.0.1/24}
HOST_IP=${HOST_IP:-172.35.0.1}
NS_A=${NS_A:-etdown-a}
NS_B=${NS_B:-etdown-b}
WAN_BRIDGE_NAME=${WAN_BRIDGE_NAME:-etdownwan0}
WAN_BRIDGE_ADDR=${WAN_BRIDGE_ADDR:-198.23.0.1/24}
WAN_GATEWAY_IP=${WAN_GATEWAY_IP:-198.23.0.1}
NS_WAN=${NS_WAN:-etdown-wan}
WAN_SERVICE_IP=${WAN_SERVICE_IP:-198.23.0.2}
WAN_SERVICE_PORT=${WAN_SERVICE_PORT:-18083}
VETH_A_HOST=${VETH_A_HOST:-etda-host}
VETH_A_NS=${VETH_A_NS:-etda-ns}
VETH_B_HOST=${VETH_B_HOST:-etdb-host}
VETH_B_NS=${VETH_B_NS:-etdb-ns}
VETH_B_WAN_HOST=${VETH_B_WAN_HOST:-etdbw-host}
VETH_B_WAN_NS=${VETH_B_WAN_NS:-etdbw-ns}
VETH_WAN_HOST=${VETH_WAN_HOST:-etdw-host}
VETH_WAN_NS=${VETH_WAN_NS:-etdw-ns}
NODE_B_WAN_ADDR=${NODE_B_WAN_ADDR:-198.23.0.10/24}
NODE_B_WAN_IP=${NODE_B_WAN_IP:-198.23.0.10}

SERVER_PORT=${SERVER_PORT:-19493}
RELAY_PORT=${RELAY_PORT:-52870}
RELAY_INTERFACE=${RELAY_INTERFACE:-etdownrel0}
KEEP_LAB=${KEEP_LAB:-0}

SERVER_PID=""
AGENT_A_PID=""
AGENT_B_PID=""
WAN_HTTP_PID=""

log() {
  printf '[agent-down-lab] %s\n' "$*"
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
    log "保留的 namespace: $NS_A $NS_B $NS_WAN"
    log "保留的 bridge: $BRIDGE_NAME $WAN_BRIDGE_NAME"
    log "手工清理命令: sudo ip netns del $NS_A; sudo ip netns del $NS_B; sudo ip netns del $NS_WAN; sudo ip link del $BRIDGE_NAME; sudo ip link del $WAN_BRIDGE_NAME; sudo rm -rf $LAB_DIR"
    return
  fi

  if [[ -n "$AGENT_A_PID" ]]; then kill "$AGENT_A_PID" >/dev/null 2>&1; fi
  if [[ -n "$AGENT_B_PID" ]]; then kill "$AGENT_B_PID" >/dev/null 2>&1; fi
  if [[ -n "$SERVER_PID" ]]; then kill "$SERVER_PID" >/dev/null 2>&1; fi
  if [[ -n "$WAN_HTTP_PID" ]]; then kill "$WAN_HTTP_PID" >/dev/null 2>&1; fi

  ip netns del "$NS_A" >/dev/null 2>&1
  ip netns del "$NS_B" >/dev/null 2>&1
  ip netns del "$NS_WAN" >/dev/null 2>&1
  ip link del "$BRIDGE_NAME" >/dev/null 2>&1
  ip link del "$WAN_BRIDGE_NAME" >/dev/null 2>&1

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
require_cmd ping
require_cmd sed
require_cmd grep
require_cmd iptables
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
heartbeat_interval: 5s
heartbeat_timeout: 90s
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

create_wan_namespace() {
  ip netns add "$NS_WAN"

  ip link add "$VETH_B_WAN_HOST" type veth peer name "$VETH_B_WAN_NS"
  ip link set "$VETH_B_WAN_NS" netns "$NS_B"
  ip link set "$VETH_B_WAN_HOST" master "$WAN_BRIDGE_NAME"
  ip link set "$VETH_B_WAN_HOST" up
  ip -n "$NS_B" addr add "$NODE_B_WAN_ADDR" dev "$VETH_B_WAN_NS"
  ip -n "$NS_B" link set "$VETH_B_WAN_NS" up
  ip -n "$NS_B" route replace default via "$WAN_GATEWAY_IP" dev "$VETH_B_WAN_NS"

  ip link add "$VETH_WAN_HOST" type veth peer name "$VETH_WAN_NS"
  ip link set "$VETH_WAN_NS" netns "$NS_WAN"
  ip link set "$VETH_WAN_HOST" master "$WAN_BRIDGE_NAME"
  ip link set "$VETH_WAN_HOST" up

  ip -n "$NS_WAN" link set lo up
  ip -n "$NS_WAN" addr add "${WAN_SERVICE_IP}/24" dev "$VETH_WAN_NS"
  ip -n "$NS_WAN" link set "$VETH_WAN_NS" up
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

wait_for_block_value() {
  local file_path=$1
  local block_key=$2
  local value_key=$3

  for _ in $(seq 1 60); do
    if [[ -f "$file_path" ]]; then
      local value
      value=$(sed -n "/\"${block_key}\"/,/^[[:space:]]*[}\]]/p" "$file_path" | grep -m1 "\"${value_key}\"" | sed -E 's/.*: *"?([^",}]+)"?.*/\1/' || true)
      if [[ -n "$value" && "$value" != "null" ]]; then
        printf '%s\n' "$value"
        return 0
      fi
    fi
    sleep 0.5
  done
  return 1
}

wait_for_file_match() {
  local file_path=$1
  local pattern=$2

  for _ in $(seq 1 60); do
    if [[ -f "$file_path" ]] && grep -Eq -- "$pattern" "$file_path"; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

wait_for_file_not_match() {
  local file_path=$1
  local pattern=$2

  for _ in $(seq 1 60); do
    if [[ -f "$file_path" ]] && ! grep -Eq -- "$pattern" "$file_path"; then
      return 0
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

  if [[ "$pattern" == "--" ]]; then
    pattern=$4
  fi

  for _ in $(seq 1 40); do
    if ip netns exec "$ns_name" bash -lc "$command_text" | grep -Eq -- "$pattern"; then
      return 0
    fi
    sleep 1
  done
  return 1
}

wait_for_command_no_match() {
  local ns_name=$1
  local command_text=$2
  local pattern=$3

  if [[ "$pattern" == "--" ]]; then
    pattern=$4
  fi

  for _ in $(seq 1 40); do
    if ! ip netns exec "$ns_name" bash -lc "$command_text" | grep -Eq -- "$pattern"; then
      return 0
    fi
    sleep 1
  done
  return 1
}

wait_for_process_exit() {
  local pid=$1
  local timeout=${2:-40}

  for _ in $(seq 1 "$timeout"); do
    if ! kill -0 "$pid" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

wait_for_http_response() {
  local ns_name=$1
  local url=$2
  local expected=$3

  for _ in $(seq 1 30); do
    local response
    response=$(ip netns exec "$ns_name" curl -fsS --max-time 2 "$url" 2>/dev/null || true)
    if [[ "$response" == "$expected" ]]; then
      return 0
    fi
    sleep 1
  done
  return 1
}

fetch_http_response() {
  local ns_name=$1
  local url=$2

  ip netns exec "$ns_name" curl -fsS --max-time 2 "$url" 2>/dev/null || true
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
    sleep 0.5
  done
  return 1
}

write_wan_echo_server() {
  cat >"$LAB_DIR/http-echo.py" <<'EOF'
from http.server import BaseHTTPRequestHandler, HTTPServer
import sys


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            body = b"ok\n"
        else:
            body = f"{self.client_address[0]}\n".encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format, *args):
        return


server = HTTPServer((sys.argv[1], int(sys.argv[2])), Handler)
server.serve_forever()
EOF
}

log "清理旧实验资源"
ip netns del "$NS_A" >/dev/null 2>&1 || true
ip netns del "$NS_B" >/dev/null 2>&1 || true
ip netns del "$NS_WAN" >/dev/null 2>&1 || true
ip link del "$VETH_A_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_B_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_B_WAN_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_WAN_HOST" >/dev/null 2>&1 || true
ip link del "$BRIDGE_NAME" >/dev/null 2>&1 || true
ip link del "$WAN_BRIDGE_NAME" >/dev/null 2>&1 || true
ip link del "$RELAY_INTERFACE" >/dev/null 2>&1 || true
rm -rf "$LAB_DIR"
mkdir -p "$LAB_DIR" "$ROOT_DIR/bin"

log "写入临时配置到 $LAB_DIR"
write_server_config
write_client_config "node-a" "token-node-a" "client" "node-b" "$LAB_DIR/client-a.yaml" "$LAB_DIR/node-a-state.json" "$LAB_DIR/node-a.key"
write_client_config "node-b" "token-node-b" "exit" "" "$LAB_DIR/client-b.yaml" "$LAB_DIR/node-b-state.json" "$LAB_DIR/node-b.key"
write_wan_echo_server

log "创建 host bridge、wan bridge 与三个 namespace"
ip link add "$BRIDGE_NAME" type bridge
ip addr add "$BRIDGE_ADDR" dev "$BRIDGE_NAME"
ip link set "$BRIDGE_NAME" up

ip link add "$WAN_BRIDGE_NAME" type bridge
ip addr add "$WAN_BRIDGE_ADDR" dev "$WAN_BRIDGE_NAME"
ip link set "$WAN_BRIDGE_NAME" up

create_namespace "$NS_A" "$VETH_A_HOST" "$VETH_A_NS" "172.35.0.11/24"
create_namespace "$NS_B" "$VETH_B_HOST" "$VETH_B_NS" "172.35.0.12/24"
create_wan_namespace

NODE_B_INITIAL_IP_FORWARD=$(ip netns exec "$NS_B" cat /proc/sys/net/ipv4/ip_forward)

log "启动公网模拟 HTTP 服务"
ip netns exec "$NS_WAN" python3 "$LAB_DIR/http-echo.py" "$WAN_SERVICE_IP" "$WAN_SERVICE_PORT" >"$LAB_DIR/wan-http.log" 2>&1 &
WAN_HTTP_PID=$!

wait_for_http_response "$NS_WAN" "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/healthz" 'ok' || {
  log "公网模拟 HTTP 服务未能启动"
  exit 1
}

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

log "等待 overlay 与 direct-tunnel 建立"
wait_for_ping "$NS_A" "10.10.0.1" || {
  log "node-a 无法 ping 通 relay 覆盖网地址"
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

NODE_A_OVERLAY_IF=$(wait_for_block_value "$LAB_DIR/node-a-state.json" overlay_wireguard interface_name) || {
  log "node-a 未收到 overlay_wireguard.interface_name"
  exit 1
}
NODE_B_OVERLAY_IF=$(wait_for_block_value "$LAB_DIR/node-b-state.json" overlay_wireguard interface_name) || {
  log "node-b 未收到 overlay_wireguard.interface_name"
  exit 1
}
NODE_A_EXIT_TUN_IF=$(wait_for_block_value "$LAB_DIR/node-a-state.json" selected_exit_tunnel interface_name) || {
  log "node-a 未收到 selected_exit_tunnel.interface_name"
  exit 1
}
NODE_B_HOSTED_TUN_IF=$(wait_for_block_value "$LAB_DIR/node-b-state.json" hosted_exit_tunnels interface_name) || {
  log "node-b 未收到 hosted_exit_tunnels.interface_name"
  exit 1
}

log "验证主动下线前数据面已建立"
wait_for_command_match "$NS_A" "ip route get 8.8.8.8" "dev ${NODE_A_EXIT_TUN_IF}" || {
  log "node-a 到公网地址的路由未切到 ${NODE_A_EXIT_TUN_IF}"
  exit 1
}
wait_for_command_match "$NS_A" "ip link show ${NODE_A_OVERLAY_IF}" "${NODE_A_OVERLAY_IF}" || {
  log "node-a 未检测到 overlay 接口 ${NODE_A_OVERLAY_IF}"
  exit 1
}
wait_for_command_match "$NS_B" "ip link show ${NODE_B_OVERLAY_IF}" "${NODE_B_OVERLAY_IF}" || {
  log "node-b 未检测到 overlay 接口 ${NODE_B_OVERLAY_IF}"
  exit 1
}
wait_for_command_match "$NS_B" "ip link show ${NODE_B_HOSTED_TUN_IF}" "${NODE_B_HOSTED_TUN_IF}" || {
  log "node-b 未检测到 hosted-exit tunnel ${NODE_B_HOSTED_TUN_IF}"
  exit 1
}
wait_for_command_match "$NS_B" "cat /proc/sys/net/ipv4/ip_forward" '^1$' || {
  log "node-b 未开启 ip_forward"
  exit 1
}
wait_for_command_match "$NS_B" "iptables -S FORWARD" -- "-A FORWARD .*${NODE_B_HOSTED_TUN_IF}" || {
  log "node-b 未检测到 ${NODE_B_HOSTED_TUN_IF} 的 FORWARD 规则"
  exit 1
}
wait_for_command_match "$NS_B" "iptables -t nat -S POSTROUTING" -- "(SNAT --to-source ${NODE_B_WAN_IP}|MASQUERADE)" || {
  log "node-b 未检测到 hosted-exit tunnel NAT 规则"
  exit 1
}
wait_for_http_response "$NS_A" "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/" "${NODE_B_WAN_IP}" || {
  OBSERVED_SOURCE=$(fetch_http_response "$NS_A" "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/")
  if [[ -z "$OBSERVED_SOURCE" ]]; then
    OBSERVED_SOURCE="<empty>"
  fi
  log "node-a 真实出网验证失败，期望源地址=${NODE_B_WAN_IP} 实际源地址=${OBSERVED_SOURCE}"
  exit 1
}

log "验证运行时快照已写入 state"
wait_for_file_match "$LAB_DIR/node-a-state.json" '"exit_service_snapshot"' || {
  log "node-a state 未持久化 exit_service_snapshot"
  exit 1
}
wait_for_file_match "$LAB_DIR/node-b-state.json" '"exit_service_snapshot"' || {
  log "node-b state 未持久化 exit_service_snapshot"
  exit 1
}

log "模拟 agent 异常退出，留下需要 agent down 清理的残留"
kill -9 "$AGENT_A_PID" >/dev/null 2>&1 || true
wait_for_process_exit "$AGENT_A_PID" 5 || {
  log "node-a agent 未按预期退出"
  exit 1
}
AGENT_A_PID=""
kill -9 "$AGENT_B_PID" >/dev/null 2>&1 || true
wait_for_process_exit "$AGENT_B_PID" 5 || {
  log "node-b agent 未按预期退出"
  exit 1
}
AGENT_B_PID=""

log "验证异常退出后残留仍在"
wait_for_command_match "$NS_A" "ip link show ${NODE_A_EXIT_TUN_IF}" "${NODE_A_EXIT_TUN_IF}" || {
  log "未检测到 client 残留 tunnel ${NODE_A_EXIT_TUN_IF}"
  exit 1
}
wait_for_command_match "$NS_B" "ip link show ${NODE_B_HOSTED_TUN_IF}" "${NODE_B_HOSTED_TUN_IF}" || {
  log "未检测到 exit 残留 tunnel ${NODE_B_HOSTED_TUN_IF}"
  exit 1
}

log "执行 agent down，验证主动下线清理与注销"
ip netns exec "$NS_A" "$BIN_PATH" agent down -config "$LAB_DIR/client-a.yaml" >"$LAB_DIR/client-a-down.log" 2>&1
ip netns exec "$NS_B" "$BIN_PATH" agent down -config "$LAB_DIR/client-b.yaml" >"$LAB_DIR/client-b-down.log" 2>&1

log "验证 client 侧 selected tunnel、overlay TUN 与路由已被 agent down 清理"
wait_for_command_no_match "$NS_A" "ip link show ${NODE_A_EXIT_TUN_IF} 2>/dev/null || true" "${NODE_A_EXIT_TUN_IF}" || {
  log "agent down 后仍检测到 client selected tunnel ${NODE_A_EXIT_TUN_IF}"
  exit 1
}
wait_for_command_no_match "$NS_A" "ip link show ${NODE_A_OVERLAY_IF} 2>/dev/null || true" "${NODE_A_OVERLAY_IF}" || {
  log "agent down 后仍检测到 client overlay 接口 ${NODE_A_OVERLAY_IF}"
  exit 1
}
wait_for_command_no_match "$NS_A" "ip route get 8.8.8.8" "dev ${NODE_A_EXIT_TUN_IF}" || {
  log "agent down 后 node-a 到公网地址的路由仍指向 ${NODE_A_EXIT_TUN_IF}"
  exit 1
}

log "验证 exit 侧 hosted tunnel、overlay TUN、FORWARD/NAT、forwarding 已被 agent down 清理"
wait_for_command_no_match "$NS_B" "ip link show ${NODE_B_HOSTED_TUN_IF} 2>/dev/null || true" "${NODE_B_HOSTED_TUN_IF}" || {
  log "agent down 后仍检测到 hosted tunnel ${NODE_B_HOSTED_TUN_IF}"
  exit 1
}
wait_for_command_no_match "$NS_B" "ip link show ${NODE_B_OVERLAY_IF} 2>/dev/null || true" "${NODE_B_OVERLAY_IF}" || {
  log "agent down 后仍检测到 exit overlay 接口 ${NODE_B_OVERLAY_IF}"
  exit 1
}
wait_for_command_no_match "$NS_B" "iptables -S FORWARD" -- "-A FORWARD .*${NODE_B_HOSTED_TUN_IF}" || {
  log "agent down 后仍检测到 ${NODE_B_HOSTED_TUN_IF} 的 FORWARD 规则"
  exit 1
}
wait_for_command_no_match "$NS_B" "iptables -t nat -S POSTROUTING" -- "(SNAT --to-source ${NODE_B_WAN_IP}|MASQUERADE)" || {
  log "agent down 后仍检测到 hosted-exit tunnel NAT 规则"
  exit 1
}
wait_for_command_match "$NS_B" "cat /proc/sys/net/ipv4/ip_forward" "^${NODE_B_INITIAL_IP_FORWARD}$" || {
  log "agent down 后 node-b 未恢复 ip_forward=${NODE_B_INITIAL_IP_FORWARD}"
  exit 1
}

log "验证本地 state 已清空注册身份与运行时恢复快照"
wait_for_file_match "$LAB_DIR/node-a-state.json" '"node_id"[[:space:]]*:[[:space:]]*""' || {
  log "agent down 后 node-a state 中 node_id 未被清空"
  exit 1
}
wait_for_file_match "$LAB_DIR/node-a-state.json" '"auth_token"[[:space:]]*:[[:space:]]*""' || {
  log "agent down 后 node-a state 中 auth_token 未被清空"
  exit 1
}
wait_for_file_not_match "$LAB_DIR/node-a-state.json" '"exit_service_snapshot"' || {
  log "agent down 后 node-a state 中仍保留 exit_service_snapshot"
  exit 1
}
wait_for_file_not_match "$LAB_DIR/node-a-state.json" '"route_snapshot"' || {
  log "agent down 后 node-a state 中仍保留 route_snapshot"
  exit 1
}
wait_for_file_match "$LAB_DIR/node-b-state.json" '"node_id"[[:space:]]*:[[:space:]]*""' || {
  log "agent down 后 node-b state 中 node_id 未被清空"
  exit 1
}
wait_for_file_match "$LAB_DIR/node-b-state.json" '"auth_token"[[:space:]]*:[[:space:]]*""' || {
  log "agent down 后 node-b state 中 auth_token 未被清空"
  exit 1
}
wait_for_file_not_match "$LAB_DIR/node-b-state.json" '"exit_service_snapshot"' || {
  log "agent down 后 node-b state 中仍保留 exit_service_snapshot"
  exit 1
}
wait_for_file_not_match "$LAB_DIR/node-b-state.json" '"route_snapshot"' || {
  log "agent down 后 node-b state 中仍保留 route_snapshot"
  exit 1
}

log "验证服务端节点记录已因 agent down 注销而被删除"
wait_for_db_scalar 'select count(*) from nodes;' '0' || {
  log "agent down 后服务端数据库中仍保留节点记录"
  exit 1
}

log "agent down 主动下线清理验证成功"
log "node-a id=${NODE_A_ID} ip=${NODE_A_IP} overlay=${NODE_A_OVERLAY_IF} selected-tunnel=${NODE_A_EXIT_TUN_IF}"
log "node-b id=${NODE_B_ID} ip=${NODE_B_IP} overlay=${NODE_B_OVERLAY_IF} hosted-tunnel=${NODE_B_HOSTED_TUN_IF}"
log "server log: $LAB_DIR/server.log"
log "client-a log: $LAB_DIR/client-a.log"
log "client-a down log: $LAB_DIR/client-a-down.log"
log "client-b log: $LAB_DIR/client-b.log"
log "client-b down log: $LAB_DIR/client-b-down.log"
log "wan-http log: $LAB_DIR/wan-http.log"

if [[ "$KEEP_LAB" == "1" ]]; then
  log "实验环境将保留，按 Ctrl+C 后清理；你可以继续检查 route、iptables、数据库和状态文件"
  while true; do sleep 3600; done
fi