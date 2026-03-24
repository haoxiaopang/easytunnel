#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
LAB_DIR=${LAB_DIR:-"$ROOT_DIR/.tmp/multi-exit-lab"}
BIN_PATH=${BIN_PATH:-"$ROOT_DIR/bin/easytunnel"}

BRIDGE_NAME=${BRIDGE_NAME:-etmexbr0}
BRIDGE_ADDR=${BRIDGE_ADDR:-172.32.0.1/24}
HOST_IP=${HOST_IP:-172.32.0.1}
NS_A=${NS_A:-etmex-a}
NS_B=${NS_B:-etmex-b}
NS_C=${NS_C:-etmex-c}
NS_D=${NS_D:-etmex-d}
NS_WAN=${NS_WAN:-etmex-wan}
WAN_BRIDGE_NAME=${WAN_BRIDGE_NAME:-etmexwan0}
WAN_BRIDGE_ADDR=${WAN_BRIDGE_ADDR:-198.20.0.1/24}
WAN_GATEWAY_IP=${WAN_GATEWAY_IP:-198.20.0.1}
WAN_SERVICE_IP=${WAN_SERVICE_IP:-198.20.0.2}
WAN_SERVICE_PORT=${WAN_SERVICE_PORT:-18081}

VETH_A_HOST=${VETH_A_HOST:-etmxa-host}
VETH_A_NS=${VETH_A_NS:-etmxa-ns}
VETH_B_HOST=${VETH_B_HOST:-etmxb-host}
VETH_B_NS=${VETH_B_NS:-etmxb-ns}
VETH_C_HOST=${VETH_C_HOST:-etmxc-host}
VETH_C_NS=${VETH_C_NS:-etmxc-ns}
VETH_D_HOST=${VETH_D_HOST:-etmxd-host}
VETH_D_NS=${VETH_D_NS:-etmxd-ns}
VETH_B_WAN_HOST=${VETH_B_WAN_HOST:-etmxbwan-host}
VETH_B_WAN_NS=${VETH_B_WAN_NS:-etmxbwan-ns}
VETH_C_WAN_HOST=${VETH_C_WAN_HOST:-etmxcwan-host}
VETH_C_WAN_NS=${VETH_C_WAN_NS:-etmxcwan-ns}
VETH_WAN_HOST=${VETH_WAN_HOST:-etmexwan-host}
VETH_WAN_NS=${VETH_WAN_NS:-etmexwan-ns}

NODE_B_WAN_ADDR=${NODE_B_WAN_ADDR:-198.20.0.10/24}
NODE_B_WAN_IP=${NODE_B_WAN_IP:-198.20.0.10}
NODE_C_WAN_ADDR=${NODE_C_WAN_ADDR:-198.20.0.11/24}
NODE_C_WAN_IP=${NODE_C_WAN_IP:-198.20.0.11}

SERVER_PORT=${SERVER_PORT:-19463}
RELAY_PORT=${RELAY_PORT:-52840}
RELAY_INTERFACE=${RELAY_INTERFACE:-etmexrelay0}
KEEP_LAB=${KEEP_LAB:-0}

SERVER_PID=""
AGENT_A_PID=""
AGENT_B_PID=""
AGENT_C_PID=""
AGENT_D_PID=""
WAN_HTTP_PID=""

log() {
	printf '[multi-exit-lab] %s\n' "$*"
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
		log "保留的 namespace: $NS_A $NS_B $NS_C $NS_D $NS_WAN"
		log "保留的 bridge: $BRIDGE_NAME $WAN_BRIDGE_NAME"
		log "手工清理命令: sudo ip netns del $NS_A; sudo ip netns del $NS_B; sudo ip netns del $NS_C; sudo ip netns del $NS_D; sudo ip netns del $NS_WAN; sudo ip link del $VETH_A_HOST; sudo ip link del $VETH_B_HOST; sudo ip link del $VETH_C_HOST; sudo ip link del $VETH_D_HOST; sudo ip link del $VETH_B_WAN_HOST; sudo ip link del $VETH_C_WAN_HOST; sudo ip link del $VETH_WAN_HOST; sudo ip link del $BRIDGE_NAME; sudo ip link del $WAN_BRIDGE_NAME; sudo rm -rf $LAB_DIR"
		return
	fi

	if [[ -n "$AGENT_A_PID" ]]; then kill "$AGENT_A_PID" >/dev/null 2>&1; fi
	if [[ -n "$AGENT_B_PID" ]]; then kill "$AGENT_B_PID" >/dev/null 2>&1; fi
	if [[ -n "$AGENT_C_PID" ]]; then kill "$AGENT_C_PID" >/dev/null 2>&1; fi
	if [[ -n "$AGENT_D_PID" ]]; then kill "$AGENT_D_PID" >/dev/null 2>&1; fi
	if [[ -n "$SERVER_PID" ]]; then kill "$SERVER_PID" >/dev/null 2>&1; fi
	if [[ -n "$WAN_HTTP_PID" ]]; then kill "$WAN_HTTP_PID" >/dev/null 2>&1; fi

	ip netns del "$NS_A" >/dev/null 2>&1
	ip netns del "$NS_B" >/dev/null 2>&1
	ip netns del "$NS_C" >/dev/null 2>&1
	ip netns del "$NS_D" >/dev/null 2>&1
	ip netns del "$NS_WAN" >/dev/null 2>&1
	ip link del "$VETH_A_HOST" >/dev/null 2>&1
	ip link del "$VETH_B_HOST" >/dev/null 2>&1
	ip link del "$VETH_C_HOST" >/dev/null 2>&1
	ip link del "$VETH_D_HOST" >/dev/null 2>&1
	ip link del "$VETH_B_WAN_HOST" >/dev/null 2>&1
	ip link del "$VETH_C_WAN_HOST" >/dev/null 2>&1
	ip link del "$VETH_WAN_HOST" >/dev/null 2>&1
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
			tail -n 60 "$file" || true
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

create_wan_namespace() {
	ip netns add "$NS_WAN"

	ip link add "$VETH_B_WAN_HOST" type veth peer name "$VETH_B_WAN_NS"
	ip link set "$VETH_B_WAN_NS" netns "$NS_B"
	ip link set "$VETH_B_WAN_HOST" master "$WAN_BRIDGE_NAME"
	ip link set "$VETH_B_WAN_HOST" up
	ip -n "$NS_B" addr add "$NODE_B_WAN_ADDR" dev "$VETH_B_WAN_NS"
	ip -n "$NS_B" link set "$VETH_B_WAN_NS" up
	ip -n "$NS_B" route replace default via "$WAN_GATEWAY_IP" dev "$VETH_B_WAN_NS"

	ip link add "$VETH_C_WAN_HOST" type veth peer name "$VETH_C_WAN_NS"
	ip link set "$VETH_C_WAN_NS" netns "$NS_C"
	ip link set "$VETH_C_WAN_HOST" master "$WAN_BRIDGE_NAME"
	ip link set "$VETH_C_WAN_HOST" up
	ip -n "$NS_C" addr add "$NODE_C_WAN_ADDR" dev "$VETH_C_WAN_NS"
	ip -n "$NS_C" link set "$VETH_C_WAN_NS" up
	ip -n "$NS_C" route replace default via "$WAN_GATEWAY_IP" dev "$VETH_C_WAN_NS"

	ip link add "$VETH_WAN_HOST" type veth peer name "$VETH_WAN_NS"
	ip link set "$VETH_WAN_NS" netns "$NS_WAN"
	ip link set "$VETH_WAN_HOST" master "$WAN_BRIDGE_NAME"
	ip link set "$VETH_WAN_HOST" up

	ip -n "$NS_WAN" link set lo up
	ip -n "$NS_WAN" addr add "${WAN_SERVICE_IP}/24" dev "$VETH_WAN_NS"
	ip -n "$NS_WAN" link set "$VETH_WAN_NS" up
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

wait_for_config_version() {
	local file_path=$1
	local expected_version=$2

	for _ in $(seq 1 60); do
		if [[ -f "$file_path" ]]; then
			local value
			value=$(grep -m1 '"last_applied_config_version"' "$file_path" | sed -E 's/.*: *([0-9]+).*/\1/' || true)
			if [[ "$value" == "$expected_version" ]]; then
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

assert_nat_rule() {
	local ns_name=$1
	local expected_target=$2
	for _ in $(seq 1 30); do
		if ip netns exec "$ns_name" iptables -t nat -S POSTROUTING | grep -F -- "-s 10.10.0.0/24" | grep -Eq -- "(SNAT --to-source ${expected_target}|MASQUERADE)"; then
			return 0
		fi
		sleep 1
	done
	return 1
}

log "清理旧实验资源"
ip netns del "$NS_A" >/dev/null 2>&1 || true
ip netns del "$NS_B" >/dev/null 2>&1 || true
ip netns del "$NS_C" >/dev/null 2>&1 || true
ip netns del "$NS_D" >/dev/null 2>&1 || true
ip netns del "$NS_WAN" >/dev/null 2>&1 || true
ip link del "$VETH_A_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_B_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_C_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_D_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_B_WAN_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_C_WAN_HOST" >/dev/null 2>&1 || true
ip link del "$VETH_WAN_HOST" >/dev/null 2>&1 || true
ip link del "$BRIDGE_NAME" >/dev/null 2>&1 || true
ip link del "$WAN_BRIDGE_NAME" >/dev/null 2>&1 || true
rm -rf "$LAB_DIR"
mkdir -p "$LAB_DIR" "$ROOT_DIR/bin"

log "写入临时配置到 $LAB_DIR"
write_server_config
write_client_config "node-a" "token-node-a" "client" "node-b" "$LAB_DIR/client-a.yaml" "$LAB_DIR/node-a-state.json" "$LAB_DIR/node-a.key"
write_client_config "node-b" "token-node-b" "exit" "" "$LAB_DIR/client-b.yaml" "$LAB_DIR/node-b-state.json" "$LAB_DIR/node-b.key"
write_client_config "node-c" "token-node-c" "exit" "" "$LAB_DIR/client-c.yaml" "$LAB_DIR/node-c-state.json" "$LAB_DIR/node-c.key"
write_client_config "node-d" "token-node-d" "client" "node-c" "$LAB_DIR/client-d.yaml" "$LAB_DIR/node-d-state.json" "$LAB_DIR/node-d.key"
write_wan_echo_server

log "创建 host bridge、wan bridge 与五个 namespace"
ip link add "$BRIDGE_NAME" type bridge
ip addr add "$BRIDGE_ADDR" dev "$BRIDGE_NAME"
ip link set "$BRIDGE_NAME" up

ip link add "$WAN_BRIDGE_NAME" type bridge
ip addr add "$WAN_BRIDGE_ADDR" dev "$WAN_BRIDGE_NAME"
ip link set "$WAN_BRIDGE_NAME" up

create_namespace "$NS_A" "$VETH_A_HOST" "$VETH_A_NS" "172.32.0.11/24"
create_namespace "$NS_B" "$VETH_B_HOST" "$VETH_B_NS" "172.32.0.12/24"
create_namespace "$NS_C" "$VETH_C_HOST" "$VETH_C_NS" "172.32.0.13/24"
create_namespace "$NS_D" "$VETH_D_HOST" "$VETH_D_NS" "172.32.0.14/24"
create_wan_namespace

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

log "启动两个 exit 节点"
ip netns exec "$NS_B" "$BIN_PATH" agent up -config "$LAB_DIR/client-b.yaml" >"$LAB_DIR/client-b.log" 2>&1 &
AGENT_B_PID=$!
NODE_B_ID=$(wait_for_file_value "$LAB_DIR/node-b-state.json" node_id) || { log "node-b 未能写出 node_id"; exit 1; }
NODE_B_IP=$(wait_for_file_value "$LAB_DIR/node-b-state.json" virtual_ip) || { log "node-b 未能写出 virtual_ip"; exit 1; }

sleep 1

ip netns exec "$NS_C" "$BIN_PATH" agent up -config "$LAB_DIR/client-c.yaml" >"$LAB_DIR/client-c.log" 2>&1 &
AGENT_C_PID=$!
NODE_C_ID=$(wait_for_file_value "$LAB_DIR/node-c-state.json" node_id) || { log "node-c 未能写出 node_id"; exit 1; }
NODE_C_IP=$(wait_for_file_value "$LAB_DIR/node-c-state.json" virtual_ip) || { log "node-c 未能写出 virtual_ip"; exit 1; }

log "启动两个 client，并分别选择不同出口"
ip netns exec "$NS_A" "$BIN_PATH" agent up -config "$LAB_DIR/client-a.yaml" >"$LAB_DIR/client-a.log" 2>&1 &
AGENT_A_PID=$!
NODE_A_ID=$(wait_for_file_value "$LAB_DIR/node-a-state.json" node_id) || { log "node-a 未能写出 node_id"; exit 1; }
NODE_A_IP=$(wait_for_file_value "$LAB_DIR/node-a-state.json" virtual_ip) || { log "node-a 未能写出 virtual_ip"; exit 1; }

SELECTED_EXIT_A=$(wait_for_file_value "$LAB_DIR/node-a-state.json" selected_exit_node_id) || { log "node-a 未能写出 selected_exit_node_id"; exit 1; }
if [[ "$SELECTED_EXIT_A" != "$NODE_B_ID" ]]; then
	log "node-a 选中的出口与 node-b 不匹配: got=${SELECTED_EXIT_A} want=${NODE_B_ID}"
	exit 1
fi

sleep 1

ip netns exec "$NS_D" "$BIN_PATH" agent up -config "$LAB_DIR/client-d.yaml" >"$LAB_DIR/client-d.log" 2>&1 &
AGENT_D_PID=$!
NODE_D_ID=$(wait_for_file_value "$LAB_DIR/node-d-state.json" node_id) || { log "node-d 未能写出 node_id"; exit 1; }
NODE_D_IP=$(wait_for_file_value "$LAB_DIR/node-d-state.json" virtual_ip) || { log "node-d 未能写出 virtual_ip"; exit 1; }

log "等待到对应出口节点的 overlay 链路建立"
wait_for_config_version "$LAB_DIR/node-b-state.json" 7 || { log "node-b 未在预期时间内应用配置 version=7"; exit 1; }
wait_for_config_version "$LAB_DIR/node-c-state.json" 7 || { log "node-c 未在预期时间内应用配置 version=7"; exit 1; }
wait_for_config_version "$LAB_DIR/node-a-state.json" 7 || { log "node-a 未在预期时间内应用配置 version=7"; exit 1; }
wait_for_config_version "$LAB_DIR/node-d-state.json" 7 || { log "node-d 未在预期时间内应用配置 version=7"; exit 1; }

NODE_A_EXIT_TUN_IF=$(wait_for_block_value "$LAB_DIR/node-a-state.json" selected_exit_tunnel interface_name) || { log "node-a 未收到 selected_exit_tunnel.interface_name"; exit 1; }
NODE_D_EXIT_TUN_IF=$(wait_for_block_value "$LAB_DIR/node-d-state.json" selected_exit_tunnel interface_name) || { log "node-d 未收到 selected_exit_tunnel.interface_name"; exit 1; }
NODE_B_HOSTED_TUN_IF=$(wait_for_block_value "$LAB_DIR/node-b-state.json" hosted_exit_tunnels interface_name) || { log "node-b 未收到 hosted_exit_tunnels.interface_name"; exit 1; }
NODE_C_HOSTED_TUN_IF=$(wait_for_block_value "$LAB_DIR/node-c-state.json" hosted_exit_tunnels interface_name) || { log "node-c 未收到 hosted_exit_tunnels.interface_name"; exit 1; }

log "先验证四个节点到 relay 覆盖网地址的链路"
wait_for_ping "$NS_A" "10.10.0.1" || { log "node-a 无法 ping 通 relay 覆盖网地址 10.10.0.1"; exit 1; }
wait_for_ping "$NS_B" "10.10.0.1" || { log "node-b 无法 ping 通 relay 覆盖网地址 10.10.0.1"; exit 1; }
wait_for_ping "$NS_C" "10.10.0.1" || { log "node-c 无法 ping 通 relay 覆盖网地址 10.10.0.1"; exit 1; }
wait_for_ping "$NS_D" "10.10.0.1" || { log "node-d 无法 ping 通 relay 覆盖网地址 10.10.0.1"; exit 1; }

log "再验证两个 client 到各自出口节点的 overlay 链路"
wait_for_ping "$NS_A" "$NODE_B_IP" || { log "node-a 无法 ping 通 node-b 的覆盖网地址 ${NODE_B_IP}"; exit 1; }
wait_for_ping "$NS_D" "$NODE_C_IP" || { log "node-d 无法 ping 通 node-c 的覆盖网地址 ${NODE_C_IP}"; exit 1; }

SELECTED_EXIT_D=$(wait_for_file_value "$LAB_DIR/node-d-state.json" selected_exit_node_id) || { log "node-d 未能写出 selected_exit_node_id"; exit 1; }
if [[ "$SELECTED_EXIT_D" != "$NODE_C_ID" ]]; then
	log "node-d 选中的出口与 node-c 不匹配: got=${SELECTED_EXIT_D} want=${NODE_C_ID}"
	exit 1
fi

log "验证两个 client 的公网默认路由都已切到 selected-exit tunnel"
wait_for_command_match "$NS_A" "ip route get 8.8.8.8" "dev ${NODE_A_EXIT_TUN_IF}" || { log "node-a 到公网地址的路由未切到 ${NODE_A_EXIT_TUN_IF}"; exit 1; }
wait_for_command_match "$NS_D" "ip route get 8.8.8.8" "dev ${NODE_D_EXIT_TUN_IF}" || { log "node-d 到公网地址的路由未切到 ${NODE_D_EXIT_TUN_IF}"; exit 1; }

log "验证两个 client 到 relay 公网地址仍保留物理路由"
wait_for_command_match "$NS_A" "ip route get ${HOST_IP}" "dev ${VETH_A_NS}|via ${HOST_IP}" || { log "node-a 到 relay 公网地址的物理保底路由不存在"; exit 1; }
wait_for_command_match "$NS_D" "ip route get ${HOST_IP}" "dev ${VETH_D_NS}|via ${HOST_IP}" || { log "node-d 到 relay 公网地址的物理保底路由不存在"; exit 1; }

log "验证两个 exit 节点已开启 forwarding 与 NAT"
wait_for_command_match "$NS_B" "cat /proc/sys/net/ipv4/ip_forward" '^1$' || { log "node-b 未开启 IPv4 forwarding"; exit 1; }
wait_for_command_match "$NS_C" "cat /proc/sys/net/ipv4/ip_forward" '^1$' || { log "node-c 未开启 IPv4 forwarding"; exit 1; }
wait_for_command_match "$NS_B" "iptables -S FORWARD" -- "-A FORWARD .*${NODE_B_HOSTED_TUN_IF}" || { log "node-b 未写入 ${NODE_B_HOSTED_TUN_IF} 的 FORWARD 规则"; exit 1; }
wait_for_command_match "$NS_C" "iptables -S FORWARD" -- "-A FORWARD .*${NODE_C_HOSTED_TUN_IF}" || { log "node-c 未写入 ${NODE_C_HOSTED_TUN_IF} 的 FORWARD 规则"; exit 1; }
wait_for_command_match "$NS_B" "iptables -t nat -S POSTROUTING" -- "(SNAT --to-source ${NODE_B_WAN_IP}|MASQUERADE)" || { log "node-b 未写入 NAT 规则"; exit 1; }
wait_for_command_match "$NS_C" "iptables -t nat -S POSTROUTING" -- "(SNAT --to-source ${NODE_C_WAN_IP}|MASQUERADE)" || { log "node-c 未写入 NAT 规则"; exit 1; }

log "验证两个 client 分别通过不同 exit 发起真实 HTTP 出网请求"
wait_for_http_response "$NS_A" "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/whoami" "${NODE_B_WAN_IP}" || {
	response=$(ip netns exec "$NS_A" curl -fsS --max-time 2 "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/whoami" 2>/dev/null || true)
	log "node-a 出网源地址不符合预期: got=${response:-<empty>} want=${NODE_B_WAN_IP}"
	exit 1
}
wait_for_http_response "$NS_D" "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/whoami" "${NODE_C_WAN_IP}" || {
	response=$(ip netns exec "$NS_D" curl -fsS --max-time 2 "http://${WAN_SERVICE_IP}:${WAN_SERVICE_PORT}/whoami" 2>/dev/null || true)
	log "node-d 出网源地址不符合预期: got=${response:-<empty>} want=${NODE_C_WAN_IP}"
	exit 1
}

log "多出口并发真实出网验证成功"
log "node-a id=${NODE_A_ID} ip=${NODE_A_IP} exit=${NODE_B_ID} wan-egress=${NODE_B_WAN_IP}"
log "node-b id=${NODE_B_ID} ip=${NODE_B_IP}"
log "node-c id=${NODE_C_ID} ip=${NODE_C_IP}"
log "node-d id=${NODE_D_ID} ip=${NODE_D_IP} exit=${NODE_C_ID} wan-egress=${NODE_C_WAN_IP}"
log "server log: $LAB_DIR/server.log"
log "client-a log: $LAB_DIR/client-a.log"
log "client-b log: $LAB_DIR/client-b.log"
log "client-c log: $LAB_DIR/client-c.log"
log "client-d log: $LAB_DIR/client-d.log"
log "wan-http log: $LAB_DIR/wan-http.log"