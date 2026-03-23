# EasyTunnel

EasyTunnel 是一个简化版的 Tailscale 一期实现，目标是让位于不同地域、可访问公网的设备通过固定公网 IP 的 VPS 组成一个覆盖网络，并支持指定网络出口。

一期的核心目标不是完整复刻 Tailscale，而是先稳定实现下面这个能力：

1. Linux 和 Windows 设备可以接入同一个覆盖网络。
2. 所有节点先通过公网 VPS 中继通信，不做 NAT 穿透。
3. 设备 A 可以指定设备 B 作为出口节点。
4. 设备 A 的公网流量可以经设备 B 所在地域出网。

当前项目采用下面的技术路线：

1. Go
2. wireguard-go 用户态 WireGuard
3. 配置文件驱动
4. SQLite 持久化控制面状态
5. 固定公网 IP 的 VPS 同时承担控制面和中继角色

## 一期范围

已经明确的一期边界如下：

1. 支持 Linux 和 Windows 作为普通客户端接入。
2. 仅支持 Linux 作为出口节点。
3. 不做 NAT 穿透，所有数据链路允许先经 VPS 中继。
4. 使用固定公网 IP 的 VPS。
5. 使用配置文件管理，不提供 Web UI。
6. 虚拟网段固定为 10.10.0.0/24。

不在一期范围内的内容包括：

1. P2P 直连和 NAT 穿透
2. DERP 类优化中继
3. 移动端支持
4. ACL 和多租户
5. Web 管理后台
6. Split DNS
7. 多出口策略
8. 指标监控和可视化控制台

## 当前实现状态

当前仓库已经完成控制面、客户端基础骨架，以及 VPS 侧最小 WireGuard 中继骨架，项目已经从“纯控制面原型”进入“可逐步联调的数据面原型”阶段。

已完成的部分：

1. Go 模块和基础工程结构已经建立。
2. CLI 入口已经建立，包含 `server`、`agent up`、`genkey` 子命令。
3. 服务端配置和客户端配置解析已经实现。
4. 节点、注册、心跳、配置同步、出口节点切换等核心数据模型已经定义。
5. SQLite 持久化已经接入，支持节点注册、心跳状态、配置版本和出口节点选择。
6. 控制面最小 REST API 已实现。
7. agent 端已经具备最小控制链路：本地状态加载、密钥生成或读取、节点注册、拉取配置、发送心跳、保存本地状态。
8. 示例配置文件已经提供。
9. 项目当前可以通过 `go build ./...` 编译通过，并能执行 `genkey` 冒烟测试。
10. 已增加 WireGuard 设备封装、Linux 网络管理器和基础路由管理器。
11. agent 已经开始直接消费控制面下发的完整 WireGuard 设备配置；当前控制面已开始显式下发 `overlay_wireguard` 作为基础覆盖网配置，agent 会优先消费该字段，并继续兼容旧的 `wireguard` 字段，以便后续把 exit relay attachment 从基础 overlay 配置中拆出来。
12. server 启动时会创建 VPS 侧最小 WireGuard relay 接口，并根据已注册节点把 peer 以 `/32` 形式写入 relay 配置。
13. server 端会自动确保 relay 私钥存在，并校验或回填 `relay_public_key`。
14. agent 已接入 `preferred_exit_node`，可自动把期望出口节点同步到控制面。
15. Linux `exit` 节点已具备最小 forwarding 与受控 NAT 工作流；在可确定出口源地址时使用 iptables `SNAT`，否则回退到 `MASQUERADE`。
16. 已为默认路由切换和 exit 节点清理增加一层最小异常恢复与幂等控制，包括新路由安装失败回滚、默认路由 fallback 恢复、exit 服务失败时的路由回滚、仅恢复 agent 自己开启的 forwarding、FORWARD 链规则回滚，以及 NAT 规则收敛与删除前检查。
17. route manager 已具备统一的路由差异同步、安装/删除双向回滚、默认路由 fallback 管理，以及路由快照持久化与启动恢复准备能力。
18. 旧的单 relay 冲突回落与冲突注入验证脚本仍保留，用于保护和回归验证历史数据面；但默认实现路径已经开始从“单 relay 冲突兜底”迁移到“overlay relay + per-exit relay instance”的模型。
19. 控制面内部已经补上按 exit 节点聚合活动客户端集合的查询基础，并已把 server 侧 relay 的内部职责初步拆成 `OverlayRelayManager` 与 `ExitRelayPool` 两层兼容骨架；`ExitRelayPool` 现在已经会维护按 exit 节点分组的实例状态表，为实例预分配接口名、监听端口和私钥路径等运行时元数据，并通过统一的 `PrepareRuntime` / `CloseRuntime` 生命周期确保实例密钥材料可用。当前阶段，server 已可以同时 bring-up 多个活动 exit 实例，并在 `CurrentConfig` 中按客户端真实返回 `selected_exit_attachment`、按出口节点真实返回带客户端 `/32` 集合的 `hosted_exit_attachments`；agent 也已开始同时消费这两类 attachment peer，并在 selected attachment 存在时剥离 overlay peer 上的默认前缀所有权，使系统默认路由仍指向隧道接口时，默认流量开始实际命中对应 attachment。当前尚未补的是“多客户端分别选择不同 exit 节点”的端到端实验脚本与系统级回归验证。

尚未完成的部分主要集中在真正的数据面和系统集成层：

1. Linux 数据面目前已经具备最小可联调闭环，并补上了一层默认路由、FORWARD 规则和 NAT 的回滚与幂等保护，但仍未覆盖完整 shutdown 回滚、持久化恢复和更稳健的异常处理。
2. Linux 出口节点虽然已具备最小 forwarding、FORWARD 链规则、受控 NAT 和默认路由切换基础，且默认路由切换失败时已能回滚并恢复到保底路径，但 shutdown 全链路回滚和持久化恢复仍未完成。
3. 虽然 server 已具备最小 relay 配置能力，并继续补强了异常恢复与清理回滚，但当前单 relay 数据面模型仍不支持多出口并发。
4. Windows 的 Wintun 接入仍未实现。
5. 当前 DNS、服务化运行和稳定性补丁仍未完成。

换句话说，当前项目已经完成“一期控制面骨架 + Linux 侧最小 relay/agent 数据面基础设施”，但还没有完成“一期可用组网”。

## 总体架构

一期采用星型拓扑，而不是完整 mesh。

逻辑结构如下：

1. 控制面负责节点注册、心跳、配置下发、出口节点选择。
2. VPS 同时承担控制面和 WireGuard 中继角色。
3. 所有客户端先与 VPS 建立覆盖网隧道。
4. 客户端之间的流量先经 VPS 转发。
5. 当客户端启用出口节点时，默认路由被切到覆盖网络，再由目标出口节点执行转发和 NAT。

简化后的流量路径：

1. 普通互访：设备 A -> VPS -> 设备 B
2. 出口节点出网：设备 A -> VPS -> 设备 B -> 公网

这样设计的原因很直接：

1. 第一阶段复杂度显著更低。
2. 不需要先解决 NAT 穿透。
3. 更容易验证控制面、路由和出口节点语义是否正确。
4. 对当前目标“指定网络出口”没有本质影响。

## 目录结构

当前项目目录按职责分层：

1. [cmd/easytunnel/main.go](cmd/easytunnel/main.go)
CLI 入口，负责子命令分发。

2. [internal/config/config.go](internal/config/config.go)
配置文件解析与基础校验。

3. [internal/model/types.go](internal/model/types.go)
控制面和 agent 共用的数据模型。

4. [internal/control/server/server.go](internal/control/server/server.go)
控制面 HTTP 服务入口和路由处理。

5. [internal/control/server/store.go](internal/control/server/store.go)
SQLite 存储、节点注册、心跳、配置版本和出口节点选择逻辑。

6. [internal/control/client/client.go](internal/control/client/client.go)
agent 调用控制面 API 的客户端封装。

7. [internal/agent/agent.go](internal/agent/agent.go)
agent 主流程、注册、拉配置、心跳和本地 state 管理。

8. [internal/state/store.go](internal/state/store.go)
本地状态持久化。

9. [internal/platform/platform.go](internal/platform/platform.go)
平台抽象接口。

10. [internal/platform/manager_linux.go](internal/platform/manager_linux.go)
Linux 平台网络管理实现，当前包含接口地址设置、基础路由安装、IPv4 forwarding、FORWARD 规则治理和受控 iptables NAT 能力。

11. [internal/route/manager.go](internal/route/manager.go)
根据控制面返回的路由目标生成并安装系统路由。

12. [internal/wg/device.go](internal/wg/device.go)
对 wireguard-go 的最小封装，负责创建设备并按 UAPI 配置 peer。

13. [internal/wgkey/key.go](internal/wgkey/key.go)
本地 X25519 密钥生成与读取。

## 控制面 API

当前已经实现的最小 API 如下：

1. `POST /api/v1/auth/register`
节点首次注册。

请求体字段：

1. `bootstrap_token`
2. `node_name`
3. `platform`
4. `role`
5. `wireguard_public_key`
6. `advertise_exit_node`

响应字段：

1. `node_id`
2. `auth_token`
3. `virtual_ip`
4. `relay_endpoint`
5. `relay_virtual_ip`
6. `config_version`
7. `heartbeat_millis`

2. `POST /api/v1/nodes/{node_id}/heartbeat`
节点心跳与配置版本同步。

3. `GET /api/v1/config/current`
拉取当前节点有效配置，支持携带 `version` 做版本比较。

4. `POST /api/v1/exit-node/select`
设置或取消当前节点的出口节点。

5. `GET /health`
服务端健康检查。

当前认证方式为一个非常轻量的一期实现：

1. 首次注册使用 bootstrap token。
2. 注册成功后服务端为节点签发 `auth_token`。
3. 后续请求通过 `X-Node-ID` 和 `X-Node-Token` 头部鉴权。

这不是最终安全设计，但足够支撑一期原型验证。

## 配置说明

项目当前提供两个示例配置：

1. [server.example.yaml](server.example.yaml)
2. [client.example.yaml](client.example.yaml)

### 服务端配置

服务端示例字段：

1. `listen_address`
控制面 HTTP 监听地址。

2. `database_path`
SQLite 数据库路径。

3. `network_cidr`
覆盖网 CIDR，目前默认 10.10.0.0/24。

4. `relay_interface_name`
VPS 上 relay WireGuard 设备名，默认 `easytunnel-relay0`。

5. `relay_endpoint`
VPS 的公网中继地址，后续客户端建立 WireGuard 时会依赖它。

6. `relay_public_key`
VPS 中继 WireGuard 公钥。可以显式填写；如果留空，server 会根据 `relay_private_key_path` 自动生成或推导。

7. `relay_private_key_path`
VPS 中继 WireGuard 私钥文件路径。server 启动时会自动确保这个文件存在。

8. `relay_virtual_ip`
VPS 在覆盖网中的虚拟地址，当前默认 10.10.0.1。

9. `bootstrap_tokens`
允许首次注册使用的 bootstrap token 列表。

10. `heartbeat_interval`
建议的心跳周期。

11. `heartbeat_timeout`
服务端判断节点超时的阈值。

### 客户端配置

当前支持 `client` 或 `exit`。

注意：Windows 一期不能作为出口节点，服务端会拒绝这类注册。
cp server.example.yaml server.yaml
cp client.example.yaml client.yaml
```
### 3. 安装依赖并编译

```bash
go mod tidy
go build ./...
```

### 4. 生成密钥

```bash
go run ./cmd/easytunnel genkey
```

或者直接让 agent 在首次启动时自动生成私钥文件。

### 5. 启动控制面

```bash
go run ./cmd/easytunnel server -config server.yaml
```

### 6. 启动 agent

```bash
go run ./cmd/easytunnel agent up -config client.yaml
```

当前 agent 会执行这些动作：

1. 加载本地 state
2. 读取或生成私钥
3. 计算公钥
4. 首次注册或恢复已有节点身份
5. 如配置了 `preferred_exit_node`，尝试把目标出口节点同步到控制面
6. 拉取当前配置并应用到本机
7. 周期性发送心跳，并上报当前 tunnel readiness

当服务端配置提供 `relay_public_key` 时，agent 还会尝试：

1. 创建名为 `easytunnel0` 的 WireGuard 设备
2. 将节点虚拟 IP 绑定到接口
3. 安装控制面下发的基础路由

当前控制面返回的 WireGuard 相关字段处于过渡阶段：

1. `overlay_wireguard` 表示基础覆盖网接入配置，后续会成为主字段。
2. 旧的 `wireguard` 和 `wireguard_peers` 仍保留，用于兼容当前 agent 和单 relay 数据面。
3. `selected_exit_attachment` 已开始由服务端按真实实例状态返回，agent 也会把它追加为本地 WireGuard peer；当 attachment 存在时，agent 会剥离 overlay peer 上的默认前缀所有权，让现有的系统默认路由继续指向隧道接口时，默认流量开始实际切到 attachment。`hosted_exit_attachments` 现在也会按出口节点返回带客户端 `/32` 的 attachment 集合，agent 会把它们追加为出口节点本地 peer，用于把对应客户端流量回送到各自的 exit relay instance；当前仍缺少多-exit 并发场景的端到端验证。

如果当前节点角色是 `exit`，agent 还会继续尝试：

1. 探测宿主机到公网的出接口
2. 开启 IPv4 forwarding
3. 对覆盖网网段按出口源地址情况应用 iptables `SNAT` 或 `MASQUERADE`

与此同时，server 现在也会尝试：

1. 创建名为 `easytunnel-relay0` 的 relay WireGuard 设备
2. 绑定 relay 虚拟 IP
3. 根据已注册节点生成 peer `/32` allowed IP 配置
4. 开启 IPv4 forwarding

注意：这仍然不代表当前已经完成真实组网。现在缺的是 nftables 兼容、shutdown 全链路回滚、持久化恢复，以及 Windows 数据面。

## 当前已知限制

这些限制在当前版本是已知且预期的：

1. 控制面当前使用 HTTP，尚未接入 TLS。
2. server 和 Linux agent 都已经开始真实创建 WireGuard 设备，因此运行需要 root 权限或等效的 `CAP_NET_ADMIN` 能力。
3. 当前已经具备最小默认路由切换与 relay 保底路由基础，但还没有完成更稳健的回滚与恢复。
4. 当前 Linux exit 节点已经具备 forwarding 规则与 NAT 规则的最小治理，但 nftables 兼容、shutdown 全链路回滚和持久化恢复仍未完成。
5. 当前 relay 虽然已经会在启动和重同步时清理自己管理的 exit 策略路由，但因为仍是“单 relay WireGuard 设备 + peer AllowedIPs 分流”的最小模型，所以同一时间只支持一个被激活的 exit 节点；如果不同客户端同时选择不同 exit 节点，控制面会明确拒绝。
6. 当前没有实现 Windows Wintun。
7. 当前没有 systemd service 或 Windows service 集成。
8. 当前没有完整的自动化测试；但仓库已经提供一个 Linux 单机实验脚本，用于验证基础 overlay 互通、出口节点选择、默认路由切换以及真实 HTTP 出网路径。

## 出口节点脚本

仓库现在还提供一个单机 Linux 出口节点验证脚本：[scripts/exit-node-lab.sh](scripts/exit-node-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 直接使用已存在的 [bin/easytunnel](bin/easytunnel) 二进制
2. 启动一个 `exit` 角色的 node-b
3. 启动一个把 `preferred_exit_node` 指向 node-b 的 node-a
4. 验证 node-a 已将出口节点选择同步到控制面
5. 验证 node-a 的公网默认路由已切到 `easytunnel0`
6. 验证 node-a 到 relay 公网地址仍保留物理保底路由
7. 在独立的“公网模拟” namespace 中启动 HTTP 回显服务
8. 验证 node-b 已开启 IPv4 forwarding 并写入 NAT 规则
9. 让 node-a 通过 tunnel 和 node-b 发起真实 HTTP 请求，并确认服务端看到的源地址已经变成 node-b 的公网侧地址

运行方式：

```bash
sudo bash scripts/exit-node-lab.sh
```

保留现场：

```bash
sudo bash scripts/exit-node-lab.sh --keep
```

注意：这个脚本现在验证的是“出口节点控制面选择 + 客户端默认路由切换 + exit 节点 forwarding/NAT + 真实 HTTP 出网路径”。

这里的“公网”仍然是单机实验里的独立 namespace，而不是真实互联网，因此它验证的是数据路径正确性，而不是第三方公网可达性或外部站点稳定性。

当前还要注意一个实现边界：这个脚本验证的是“单个被激活 exit 节点”的真实出网路径。对于“多个不同 exit 节点同时被不同客户端选中”的场景，当前控制面会直接拒绝，因为 relay 还没有实现多出口并发分流所需的更完整数据面模型。

仓库还提供一个 relay 冲突注入验证脚本：[scripts/relay-conflict-lab.sh](scripts/relay-conflict-lab.sh)

这个脚本会先让节点完成正常注册和单出口选择，再直接向 SQLite 注入“两个不同 client 选择两个不同 exit 节点”的冲突状态，然后重启 server，验证：

1. relay 仍能以安全基线启动
2. relay 接口仍然存在
3. 已清理冲突前残留的 exit 策略路由

当 relay 因这种冲突进入安全基线时，`/health` 仍会返回整体存活状态，但会额外携带 `relay.mode=safe-baseline` 和对应 `reason`，用于区分“服务可用但 relay 已降级”与“relay 正常转发”两种状态。

运行方式：

```bash
go build -o ./bin/easytunnel ./cmd/easytunnel
sudo bash scripts/relay-conflict-lab.sh
```

## 开发路线

按当前实施进度，工作可以分为六个切片；其中前四个切片已经完成或基本打通，后两个切片仍主要处于待实现状态：

1. Slice A
已完成配置模型、核心类型、CLI 骨架和本地 state 存储接口。

2. Slice B
已完成控制面最小实现，包含注册、心跳、配置下发、SQLite 持久化，以及出口节点选择的基础治理。

3. Slice C
已完成 Linux 客户端最小闭环，包含 WireGuard 设备、虚拟 IP、覆盖网互通、基础路由应用和控制面重配置状态流转。

4. Slice D
已基本打通 Linux 出口节点能力，包含 forwarding、FORWARD 规则治理、受控 NAT、默认路由切换与回滚，以及真实出网验证；后续仍需补 nftables 兼容、shutdown 全链路回滚和更完整恢复能力。

5. Slice E
Windows 普通客户端接入，目标是完成 Wintun、路由安装、覆盖网互通；当前仍未开始实际数据面实现。

6. Slice F
稳定性收尾，补控制面退避重试、shutdown 清理、重启恢复、更完整的故障回滚与测试体系；当前只完成了其中一部分基础回滚和验证脚本。

## Todo List

下面的 Todo 按“已完成”和“剩余工作”分组，避免同一事项在多个分组中重复出现。

### 已完成

- [x] 建立 Go 模块、基础目录结构和 CLI 入口
- [x] 实现服务端和客户端配置解析
- [x] 定义核心数据模型和控制面基础协议
- [x] 接入 SQLite，完成节点注册、心跳、配置版本和出口节点选择的最小存储逻辑
- [x] 实现最小控制面 API
- [x] 实现 agent 的最小控制循环：本地 state、密钥生成、注册、拉配置、心跳
- [x] 提供示例配置文件
- [x] 完成基础编译测试和 `genkey` 冒烟测试
- [x] 接入 wireguard-go 最小封装，支持客户端侧创建 WireGuard 设备并下发基础 peer 配置
- [x] 实现 Linux 网络管理器最小骨架，支持接口地址设置、基础路由安装和最小 NAT 能力
- [x] 实现基础 route manager，将控制面返回的路由应用到 Linux 平台
- [x] 将 `preferred_exit_node` 接入 agent 行为，可自动同步出口节点选择
- [x] 为 Linux `exit` 节点接入最小 forwarding 与受控 NAT 工作流
- [x] 让 route manager 按顺序应用默认路由切换，并为 relay 公网地址保留 physical 路由基础
- [x] 提供 Linux 出口节点真实出网验证脚本，用于验证 overlay 互通、出口节点选择、默认路由切换、NAT 和真实 HTTP 出网路径
- [x] 为默认路由切换和 exit 清理补充最小异常恢复与幂等控制
- [x] 让服务端运行最小 WireGuard 中继面，并在启动、注册和出口切换时同步 relay peer 与 exit 策略路由
- [x] 提供 relay 冲突注入验证脚本，并验证冲突场景下 relay 安全基线回落、接口存活与 exit 策略路由清理

### 一期剩余工作

下面按当前实际实施顺序排列，而不是按最初拆分顺序排列。

- [ ] 继续完善服务端 WireGuard 中继面的异常恢复与清理回滚
- [ ] 为多出口并发设计并实现新的 relay 数据面模型（设计草案见 [docs/relay-multi-exit-design.md](docs/relay-multi-exit-design.md)）
- [ ] 将当前 shutdown 清理扩展为覆盖 DNS、路由、NAT、TUN 的完整反向回滚
- [ ] 将本地 state 从当前仅保存路由快照扩展为可保存路由、NAT、DNS 的恢复元数据
- [ ] 在当前 `disconnected` 基础上为 agent 增加控制面不可达时的退避重试逻辑
- [ ] 将控制面现有节点状态枚举和心跳时间戳落实为状态老化逻辑，区分 healthy、unhealthy、stale
- [ ] 在控制面当前全局递增 `config_version` 基础上补充更完整的配置版本和变更原因记录
- [ ] 补充服务端和客户端单元测试
- [ ] 补充控制面 API 的集成测试
- [ ] 实现 `status` 或类似调试命令，方便查看本地节点状态
- [ ] 实现 `agent down` 命令，支持主动下线和清理本地网络状态
- [ ] 实现 Windows 平台具体网络层，而不是当前的占位平台接口
- [ ] 接入 Wintun，实现 Windows 普通客户端接入
- [ ] 实现 Windows 覆盖网路由安装
- [ ] 验证 Windows 普通客户端通过 Linux 出口节点访问公网
- [ ] 补充 Windows 客户端验证清单
- [ ] 支持 Linux 上以 systemd 方式运行
- [ ] 支持 Windows 上以 service 方式运行
- [ ] 兼容 Linux 的 iptables 和 nftables 两种环境
- [ ] 为服务端增加 TLS 支持，避免明文 HTTP
- [ ] 为客户端增加更严格的服务端身份校验和配置完整性校验
- [ ] 在控制面中增加更严格的安全模型，替换当前简化的 bootstrap token + auth token 方案

### 二期及以后

- [ ] NAT 穿透和 P2P 直连
- [ ] DERP 类中继优化
- [ ] Web UI 或可视化控制台
- [ ] ACL 和多租户能力
- [ ] 多出口策略和策略路由
- [ ] Split DNS
- [ ] 指标监控和运行时观测面板
- [ ] 更完善的安全模型和密钥轮换

## 验证目标

一期完成时，至少应当验证下面这些结果：

1. 控制面可以为节点分配虚拟 IP。
2. 两台 Linux 节点可以通过虚拟 IP 互通。
3. 节点间流量可以经 VPS 中继转发。
4. Linux 出口节点开启 forwarding 和 NAT 后，另一台客户端可以通过它访问公网。
5. 启用出口节点后，客户端公网出口 IP 变为目标出口节点所在地域。
6. Windows 作为普通客户端可以加入网络，并通过 Linux 出口节点访问公网。
7. 切换默认路由时，到 VPS 的保底路由仍然有效。
8. agent 重启或控制面短时不可用时，本地状态能恢复到合理状态。

## 风险与注意事项

一期实现中最需要警惕的几个问题：

1. 默认路由切换容易导致控制面自锁。
2. Linux 上 iptables 和 nftables 环境差异会带来兼容性问题。
3. Windows 网络栈集成复杂度不低，尤其是 Wintun 和路由管理。
4. DNS 改写很容易扩大故障面，所以当前默认策略应尽量保守。
5. 由于一期采用星型中继，VPS 带宽和单点稳定性会成为瓶颈。

## 当前结论

当前仓库已经具备“继续开发一期 MVP”的基础，但还不能视为一个真正可用的 VPN。

更准确地说，它现在是：

1. 一个已经开始工作的控制面原型
2. 一个具备注册和配置同步基础能力的 agent 原型
3. 一个已经具备最小 Linux 数据面和出口出网能力、但仍需补稳定性和 Windows 支持的组网项目

后续工作的重心非常明确：先把 Linux 数据面做通，再把 Linux 出口节点做稳，最后补 Windows 普通客户端。