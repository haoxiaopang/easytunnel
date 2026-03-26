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
2. CLI 入口已经建立，包含 `server`、`agent up`、`agent status`、`agent down`、`genkey` 子命令。
3. 服务端配置和客户端配置解析已经实现。
4. 节点、注册、心跳、配置同步、出口节点切换等核心数据模型已经定义。
5. SQLite 持久化已经接入，支持节点注册、心跳状态、配置版本和出口节点选择。
6. 控制面最小 REST API 已实现。
7. agent 端已经具备最小控制链路：本地状态加载、密钥生成或读取、节点注册、拉取配置、发送心跳、保存本地状态。
8. 示例配置文件已经提供。
9. 项目当前可以通过 `go build ./...` 编译通过，并能执行 `genkey` 冒烟测试。
10. 已增加 WireGuard 设备封装、Linux 网络管理器和基础路由管理器。
11. agent 已经开始直接消费控制面下发的完整 WireGuard 设备配置；当前控制面已开始显式下发 `overlay_wireguard` 作为基础覆盖网配置，agent 会优先消费该字段，并继续兼容旧的 `wireguard` 字段，以维持当前稳定路径。
12. server 启动时会创建 VPS 侧最小 WireGuard relay 接口，并根据已注册节点把 peer 以 `/32` 形式写入 relay 配置。
13. server 端会自动确保 relay 私钥存在，并校验或回填 `relay_public_key`。
14. agent 已接入 `preferred_exit_node`，可自动把期望出口节点同步到控制面。
15. Linux `exit` 节点已具备最小 forwarding 与受控 NAT 工作流；在可确定出口源地址时使用 iptables `SNAT`，否则回退到 `MASQUERADE`。
16. 已为默认路由切换和 exit 节点清理增加一层最小异常恢复与幂等控制，包括新路由安装失败回滚、默认路由 fallback 恢复、exit 服务失败时的路由回滚、仅恢复 agent 自己开启的 forwarding、FORWARD 链规则回滚，以及 NAT 规则收敛与删除前检查。
17. route manager 已具备统一的路由差异同步、安装/删除双向回滚、默认路由 fallback 管理，以及路由快照持久化与启动恢复准备能力。
18. 稳定的单出口路径继续沿用已验证通过的数据面；与历史单-relay 冲突模型相关的验证脚本仅作为兼容回归保留，不再代表当前主线架构。
19. 多出口实验路线已经从“overlay relay + 第二层 WG attachment relay”收敛到“基础 overlay WG + client/exit 直连 IP tunnel”。当前控制面已经下发 `selected_exit_tunnel` 与 `hosted_exit_tunnels`，agent 侧已按 client 侧 selected-exit tunnel 与 exit 侧 hosted-exit tunnel 分离运行态和恢复快照；server 继续只承担基础 overlay relay 和控制面职责，历史 experimental per-exit relay 过渡层已经从主实现中删除，同时本地 state 仍兼容旧的 combined tunnel 快照读取。
20. 当前仓库内两条验证路径都已经重新通过：`scripts/exit-node-lab.sh` 可稳定验证单出口真实 HTTP 出网，`scripts/multi-exit-lab.sh` 可验证两个 client 同时选择不同 exit 时的真实 HTTP 出网。
21. 控制面已支持节点主动注销、心跳超时自动清理 stale node、复用 bootstrap token 重新注册；server relay 启动前会先清理 stale 节点，并在检测到残留 relay 接口时先清理再重试创建设备；relay 地址设置失败时会回滚 peer 配置，relay sync 失败时也会回滚内存 runtime 状态。当前已补上这些恢复路径，以及 forwarding ownership 启动/关闭路径对应的服务端故障注入测试，并增加了单机 server 重启残留现场实验脚本。

尚未完成的部分主要集中在真正的数据面和系统集成层：

1. Linux 数据面目前已经具备最小可联调闭环，并已把 shutdown 清理扩展到 DNS、路由、NAT、TUN 的统一反向回滚，以及启动阶段基于本地 state 的恢复清理；但更稳健的异常处理、平台覆盖和长期稳定性仍需继续补强。
2. Linux 出口节点虽然已具备最小 forwarding、FORWARD 链规则、受控 NAT 和默认路由切换基础，且默认路由切换失败时已能回滚并恢复到保底路径；当前 shutdown/启动恢复已经覆盖 DNS、路由、hosted-exit tunnel、FORWARD、NAT 与 forwarding，但更完整的 system integration 仍未完成。
3. 虽然 server 已具备最小 relay 配置能力，并继续补强了 stale 节点清理、残留 relay 接口启动恢复和 relay sync 失败回滚，但多出口路径当前仍属于实验能力，尚未承诺稳定性、自动恢复和长期兼容性。
4. Windows 的 Wintun 接入仍未实现。
5. 当前 Windows service 集成、更完整的 DNS 能力和稳定性补丁仍未完成。

换句话说，当前项目已经完成“一期控制面骨架 + Linux 侧最小 relay/agent 数据面基础设施”，但还没有完成“一期可用组网”。

## 总体架构

一期采用星型拓扑，而不是完整 mesh。

逻辑结构如下：

1. 控制面负责节点注册、心跳、配置下发、出口节点选择。
2. VPS 同时承担控制面和 WireGuard 中继角色。
3. 所有客户端先与 VPS 建立覆盖网隧道。
4. 客户端之间的流量先经 VPS 转发。
5. 当客户端启用出口节点时，默认路由会进一步切到一条建立在 overlay 之上的 client/exit IP tunnel，再由目标出口节点执行转发和 NAT。

简化后的流量路径：

1. 普通互访：设备 A -> VPS -> 设备 B
2. 出口节点出网：设备 A -> overlay WG -> 设备 B -> 公网

其中第二条路径的含义是：

1. client 与 exit 的默认出网流量先进入一条建立在 overlay 之上的 IP tunnel。
2. 这条 tunnel 的外层仍然通过 VPS relay 转发。
3. VPS 不再负责 client 到 exit 的第二层数据面分流或转发。

这样设计的原因很直接：

1. 第一阶段复杂度显著更低。
2. 不需要先解决 NAT 穿透。
3. 更容易验证控制面、路由和出口节点语义是否正确。
4. 对当前目标“指定网络出口”没有本质影响。

## 目录结构

当前仓库的主要目录和职责如下：

1. [cmd/easytunnel/main.go](cmd/easytunnel/main.go)
CLI 入口，负责 `server`、`agent up`、`agent status`、`agent down`、`genkey` 等子命令分发。

2. [internal/agent/agent.go](internal/agent/agent.go)
agent 主流程，负责注册、拉配置、心跳、本地状态保存，以及 overlay WireGuard、selected-exit tunnel、DNS、exit NAT/FORWARD 的应用与回滚。

3. [internal/config/config.go](internal/config/config.go)
服务端和客户端配置解析与基础校验。

4. [internal/control/client/client.go](internal/control/client/client.go)
agent 调用控制面 API 的客户端封装。

5. [internal/control/server/server.go](internal/control/server/server.go)
控制面 HTTP 服务入口和路由处理。

6. [internal/control/server/store.go](internal/control/server/store.go)
SQLite 存储、节点注册、心跳、配置版本、出口节点选择，以及配置快照生成逻辑。

7. [internal/control/server/relay.go](internal/control/server/relay.go)
server 侧 relay 管理入口，负责 overlay relay 状态同步，以及 selected-exit 和 hosted-exit tunnel 配置增强。

8. [internal/control/server/relay_overlay_linux.go](internal/control/server/relay_overlay_linux.go)
Linux 下的基础 overlay relay 设备管理。

9. [internal/control/server/relay_exit_pool_linux.go](internal/control/server/relay_exit_pool_linux.go)
基于基础 overlay relay 的 server 侧 exit tunnel runtime 同步与生命周期收敛。

10. [internal/model/types.go](internal/model/types.go)
控制面和 agent 共用的数据模型，包括 `overlay_wireguard`、`selected_exit_tunnel`、`hosted_exit_tunnels` 等结构。

12. [internal/platform/platform.go](internal/platform/platform.go)
平台抽象接口。

13. [internal/platform/manager_linux.go](internal/platform/manager_linux.go)
Linux 平台网络管理实现，当前包含接口地址设置、基础路由安装、IPv4 forwarding、FORWARD 规则治理、受控 iptables NAT、接口删除以及 IP tunnel 生命周期管理。

14. [internal/platform/manager_default.go](internal/platform/manager_default.go)
非 Linux 平台的占位实现。

15. [internal/route/manager.go](internal/route/manager.go)
根据控制面返回的路由目标生成并安装系统路由，包含默认路由 fallback 与恢复逻辑。

16. [internal/state/store.go](internal/state/store.go)
本地状态持久化，包含最近收到的配置、路由快照，以及 DNS 和 exit 服务恢复元数据。

17. [internal/wg/device.go](internal/wg/device.go)
对 wireguard-go 的最小封装，负责创建设备并按 UAPI 配置 peer。

18. [internal/wgkey/key.go](internal/wgkey/key.go)
本地 X25519 密钥生成与读取。

19. [scripts/exit-node-lab.sh](scripts/exit-node-lab.sh)
稳定单出口验证脚本。

20. [scripts/multi-exit-lab.sh](scripts/multi-exit-lab.sh)
当前多出口 direct-tunnel 实验验证脚本。

21. [scripts/exit-recovery-lab.sh](scripts/exit-recovery-lab.sh)
验证 direct-tunnel 路径中 client 侧 selected-exit tunnel 与 exit 侧 hosted-exit tunnel 在异常退出后的启动恢复清理。

22. [scripts/shutdown-cleanup-lab.sh](scripts/shutdown-cleanup-lab.sh)
验证正常 shutdown 路径下 client/exit 双侧 route、selected/hosted tunnel、overlay TUN、FORWARD/NAT、forwarding 与本地 state 清理。

23. [scripts/agent-down-lab.sh](scripts/agent-down-lab.sh)
验证 agent 异常退出留下残留后，执行 `agent down` 能否主动清理本地运行态并完成注销。

24. [scripts/node-reregister-lab.sh](scripts/node-reregister-lab.sh)
验证同一个节点先注册为 client，再改为 exit 并修改 node_name 后，无需删库即可重新注册。

25. [scripts/server-relay-restart-lab.sh](scripts/server-relay-restart-lab.sh)
验证 server 异常退出后，relay 接口残留或同名残留接口存在时，重启能否自动清理并恢复 relay 服务。

26. [deploy/systemd](deploy/systemd)
Linux `systemd` unit 模板目录，包含 agent 模板单元和 server 单元。

27. [docs/systemd.md](docs/systemd.md)
Linux `systemd` 集成说明文档。

28. [docs/relay-multi-exit-design.md](docs/relay-multi-exit-design.md)
当前多出口架构设计文档。

29. [configs/real-env](configs/real-env)
真实环境配置样例目录。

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

3. `DELETE /api/v1/nodes/{node_id}`
节点主动注销；服务端会删除节点记录、清理相关出口选择，并释放该节点占用的 bootstrap token。

4. `GET /api/v1/config/current`
拉取当前节点有效配置，支持携带 `version` 做版本比较。

5. `POST /api/v1/exit-node/select`
设置或取消当前节点的出口节点。

6. `GET /health`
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

### 2. 准备本地配置文件

```bash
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

### 7. 查看本地节点状态

```bash
go run ./cmd/easytunnel agent status -config client.yaml
```

这个命令只读取本地配置和 state 文件，不依赖控制面在线；适合排查当前节点已注册身份、最近一次收到/应用的配置版本、selected exit、以及 route/DNS/exit service 恢复快照是否仍有残留。

### 8. 主动下线并清理本地状态

```bash
go run ./cmd/easytunnel agent down -config client.yaml
```

这个命令会尝试主动向控制面注销当前节点，并复用现有 cleanup 路径清理本地 route、DNS、selected/hosted tunnel、overlay TUN、FORWARD/NAT 等运行态残留。
如果控制面注销失败，命令仍会继续清理本地运行态，但会保留本地注册身份，便于后续恢复或重试。

### 9. 以 systemd 方式运行

仓库当前已提供最小 Linux `systemd` 集成文件：

1. [deploy/systemd/easytunnel-agent@.service](deploy/systemd/easytunnel-agent@.service)
2. [deploy/systemd/easytunnel-server.service](deploy/systemd/easytunnel-server.service)
3. [docs/systemd.md](docs/systemd.md)

其中 agent 单元会把 `systemctl stop` 映射到：

```bash
/usr/local/bin/easytunnel agent down -config /etc/easytunnel/<instance>.yaml
```

也就是说，systemd 停止 agent 时会沿用当前 `agent down` 的主动注销和本地清理语义，而不是直接杀进程。

当前 agent 会执行这些动作：

1. 加载本地 state
2. 读取或生成私钥
3. 计算公钥
4. 首次注册或恢复已有节点身份
5. 当本地 `node_name`、`role`、`platform` 等注册身份发生变化时，先注销旧节点，再重新注册
6. 如果服务端已因超时清理忘记当前节点，自动清空本地注册身份并重新注册
7. 如配置了 `preferred_exit_node`，尝试把目标出口节点同步到控制面
8. 拉取当前配置并应用到本机
9. 周期性发送心跳，并上报当前 tunnel readiness

当服务端配置提供 `relay_public_key` 时，agent 还会尝试：

1. 创建名为 `easytunnel0` 的 WireGuard 设备
2. 将节点虚拟 IP 绑定到接口
3. 安装控制面下发的基础路由

当前控制面返回的网络字段处于当前实现可用状态：

1. `overlay_wireguard` 表示基础覆盖网接入配置，是当前主数据面字段。
2. 旧的 `wireguard` 和 `wireguard_peers` 仍保留，用于兼容当前 agent 和稳定的单出口路径。
3. `selected_exit_tunnel` 与 `hosted_exit_tunnels` 用于当前多出口实验路线：client 与 selected exit 在已有 overlay 可达性的基础上直接建立 IP tunnel。
4. 旧的 `selected_exit_attachment` 与 `hosted_exit_attachments` 已经从当前主模型和主流程中移除，不再代表当前架构。

如果当前节点角色是 `exit`，agent 还会继续尝试：

1. 探测宿主机到公网的出接口
2. 开启 IPv4 forwarding
3. 对覆盖网网段按出口源地址情况应用 iptables `SNAT` 或 `MASQUERADE`

与此同时，server 现在也会尝试：

1. 创建名为 `easytunnel-relay0` 的 relay WireGuard 设备
2. 绑定 relay 虚拟 IP
3. 根据已注册节点生成 peer `/32` allowed IP 配置
4. 开启 IPv4 forwarding

注意：这仍然不代表当前已经完成真实组网。现在缺的是 nftables 兼容、更完整的恢复策略，以及 Windows 数据面。

## 当前已知限制

这些限制在当前版本是已知且预期的：

1. 控制面当前使用 HTTP，尚未接入 TLS。
2. server 和 Linux agent 都已经开始真实创建 WireGuard 设备，因此运行需要 root 权限或等效的 `CAP_NET_ADMIN` 能力。
3. 当前已经具备最小默认路由切换、relay 保底路由、节点主动注销、stale node 自动清理，以及服务端 relay sync 内存态回滚基础，但还没有完成更稳健的全链路恢复。
4. 当前 Linux exit 节点已经具备 forwarding 规则与 NAT 规则的最小治理，并补上了 shutdown/启动恢复阶段对 DNS、路由、NAT、TUN 的清理；但 nftables 兼容、更完整的 DNS 能力和长期恢复策略仍未完成。
5. 单出口稳定路径已经验证通过；多出口路径也已经按“基础 overlay WG + client/exit 直连 IP tunnel”的实验模型跑通，但当前仍只应视为实验能力。
6. 当前没有实现 Windows Wintun。
7. 当前已提供 Linux `systemd` unit 模板和安装说明文档，但仍未覆盖发行版打包、自动安装脚本和 Windows service 集成。
8. 当前没有完整的自动化测试；但仓库已经提供 Linux 单机实验脚本，其中 `scripts/exit-node-lab.sh` 可用于验证稳定的单出口真实 HTTP 出网路径，`scripts/multi-exit-lab.sh` 可用于验证当前多出口实验实现的端到端真实 HTTP 出网结果，`scripts/exit-recovery-lab.sh` 可用于验证 direct-tunnel 路径下 client/exit 双侧异常退出后的启动恢复清理，`scripts/shutdown-cleanup-lab.sh` 可用于验证正常 shutdown 路径下 client/exit 双侧 route、TUN、FORWARD/NAT 与本地 state 清理，`scripts/agent-down-lab.sh` 可用于验证残留现场下 `agent down` 的主动下线清理与注销，`scripts/node-reregister-lab.sh` 可用于验证 node 身份变更后的无需删库重注册，`scripts/server-relay-restart-lab.sh` 可用于验证 server relay 残留接口恢复。

## 出口节点脚本

仓库现在还提供一个单机 Linux 出口节点验证脚本：[scripts/exit-node-lab.sh](scripts/exit-node-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 直接使用已存在的 [bin/easytunnel](bin/easytunnel) 二进制
2. 启动一个 `exit` 角色的 node-b
3. 启动两个把 `preferred_exit_node` 都指向 node-b 的 client：node-a 和 node-c
4. 验证两个 client 都已将出口节点选择同步到控制面
5. 验证两个 client 的公网默认路由都已切到各自的 `selected-exit tunnel`
6. 验证两个 client 到 relay 公网地址仍保留物理保底路由
7. 在独立的“公网模拟” namespace 中启动 HTTP 回显服务
8. 验证 node-b 已开启 IPv4 forwarding，并为两个 client 按 `hosted_exit_tunnels` 写入对应的 FORWARD 和 NAT 规则
9. 让两个 client 通过各自的 selected-exit tunnel 和 node-b 发起真实 HTTP 请求，并确认服务端看到的源地址都已经变成 node-b 的公网侧地址

运行方式：

```bash
sudo bash scripts/exit-node-lab.sh
```

保留现场：

```bash
sudo bash scripts/exit-node-lab.sh --keep
```

注意：这个脚本现在验证的是“两个 client 共享一个 exit 节点时的控制面选择 + 客户端默认路由切换 + exit 节点 forwarding/NAT + 真实 HTTP 出网路径”。

这里的“公网”仍然是单机实验里的独立 namespace，而不是真实互联网，因此它验证的是数据路径正确性，而不是第三方公网可达性或外部站点稳定性。

当前还要注意一个实现边界：这个脚本验证的是“多个 client 共享单个被激活 exit 节点”的真实出网路径；多个不同 exit 节点同时被不同客户端选中的场景，已经由单独的多出口实验脚本覆盖。

仓库还提供一个多出口实验脚本：[scripts/multi-exit-lab.sh](scripts/multi-exit-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 启动两个 Linux exit 节点和两个 client。
2. 让两个 client 分别选择不同的 exit 节点。
3. 验证四个节点到 relay 覆盖网地址的连通性。
4. 验证两个 client 到各自 selected exit 的 overlay 连通性。
5. 验证两个 client 的默认路由都已经切到各自的 selected-exit tunnel。
6. 验证到 relay 公网地址的物理保底路由仍然存在。
7. 验证两个 exit 节点都已经写入对应的 forwarding 和 NAT 规则。
8. 验证两个 client 真实 HTTP 出网时分别呈现不同的公网出口地址。

运行方式：

```bash
sudo bash scripts/multi-exit-lab.sh
```

仓库还提供一个异常恢复验证脚本：[scripts/exit-recovery-lab.sh](scripts/exit-recovery-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 先建立单出口真实出网路径，并确认 client 侧和 exit 侧都已经持久化 `exit_service_snapshot`。
2. 直接杀掉 client agent 和 exit agent 进程，模拟 direct-tunnel 双侧异常退出。
3. 验证异常退出后，client 侧 selected-exit tunnel、exit 侧 hosted-exit tunnel、FORWARD、NAT 和 forwarding 状态仍残留在系统里。
4. 停掉 server，在控制面不可达的情况下分别重启 client 和 exit agent。
5. 验证启动恢复逻辑会根据本地 state 清理 client 侧 selected-exit tunnel，以及 exit 侧 hosted-exit tunnel、FORWARD、NAT，并把 `ip_forward` 恢复到启动前原值。
6. 验证清理完成后，client 和 exit 两侧本地 state 中的 `exit_service_snapshot` 都会被清空。

运行方式：

```bash
sudo bash scripts/exit-recovery-lab.sh
```

仓库还提供一个正常 shutdown 清理验证脚本：[scripts/shutdown-cleanup-lab.sh](scripts/shutdown-cleanup-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 先建立单出口真实出网路径，并确认 client 与 exit 两侧都已经写出运行时恢复快照。
2. 向 client agent 和 exit agent 发送 `SIGTERM`，触发正常 shutdown 路径。
3. 验证 client 侧 selected-exit tunnel、overlay TUN 与默认路由切换已被清理。
4. 验证 exit 侧 hosted-exit tunnel、overlay TUN、FORWARD、NAT 与 `ip_forward` 已恢复到启动前状态。
5. 验证 client 和 exit 两侧本地 state 中的 `route_snapshot`、`exit_service_snapshot`、`dns_snapshot` 都已被清空。
6. 验证服务端数据库中的节点记录已因正常注销而被删除。

运行方式：

```bash
sudo bash scripts/shutdown-cleanup-lab.sh
```

仓库还提供一个 `agent down` 主动下线验证脚本：[scripts/agent-down-lab.sh](scripts/agent-down-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 先建立单出口真实出网路径，并确认 client 与 exit 两侧都已经写出运行时恢复快照。
2. 直接杀掉 client agent 和 exit agent，模拟需要 `agent down` 接管清理的残留现场。
3. 验证异常退出后，client 侧 selected-exit tunnel、exit 侧 hosted-exit tunnel、overlay TUN、FORWARD、NAT 和 forwarding 状态仍残留在系统里。
4. 在控制面仍然可达的情况下，分别执行 client 与 exit 的 `agent down`。
5. 验证 `agent down` 会清理 client 侧 selected-exit tunnel、exit 侧 hosted-exit tunnel、双侧 overlay TUN、FORWARD、NAT，并把 `ip_forward` 恢复到启动前原值。
6. 验证 client 和 exit 两侧本地 state 中的注册身份与运行时恢复快照都被清空，且服务端数据库中的节点记录已被删除。

运行方式：

```bash
sudo bash scripts/agent-down-lab.sh
```

仓库还提供一个节点重注册验证脚本：[scripts/node-reregister-lab.sh](scripts/node-reregister-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 启动单机控制面与一个 Linux namespace 中的单节点 agent。
2. 先让这个节点以 `client` 身份和固定 bootstrap token 注册。
3. 停掉 agent，验证正常退出会触发注销，并释放对应 bootstrap token。
4. 复用同一个 state 文件、同一个私钥文件、同一个 bootstrap token，把配置改成新的 `node_name` 和 `exit` 角色后再次启动。
5. 验证服务端数据库里只保留新的节点记录，且新的 `node_name`、`role=exit`、`advertise_exit_node=1` 都已经生效。
6. 验证整个过程不需要手工删除数据库中的旧节点条目。

运行方式：

```bash
sudo bash scripts/node-reregister-lab.sh
```

仓库还提供一个 server relay 重启残留恢复验证脚本：[scripts/server-relay-restart-lab.sh](scripts/server-relay-restart-lab.sh)

这个脚本会在一台 Linux 主机上完成下面这些动作：

1. 启动单机控制面和一个 client，先让 server 创建 relay 接口并写入最小 peer 状态。
2. 直接杀掉 server，模拟异常退出。
3. 如果异常退出后 relay 接口确实残留，则直接使用该残留现场；如果当前内核/环境没有留下残留接口，则额外创建一个同名 dummy 接口模拟残留冲突。
4. 用同一个数据库和 relay 私钥重启 server。
5. 验证 server 会自动清理同名残留接口，并恢复 relay 服务监听。
6. 重启 client，验证控制面和 relay 在恢复后继续可用。

运行方式：

```bash
sudo bash scripts/server-relay-restart-lab.sh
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
已基本打通 Linux 出口节点能力，包含 forwarding、FORWARD 规则治理、受控 NAT、默认路由切换与回滚，以及 shutdown/启动恢复阶段对 DNS、路由、NAT、TUN 的统一清理和真实出网验证；后续仍需补 nftables 兼容和更完整恢复能力。

5. Slice E
Windows 普通客户端接入，目标是完成 Wintun、路由安装、覆盖网互通；当前仍未开始实际数据面实现。

6. Slice F
稳定性收尾，补 shutdown 清理、重启恢复、更完整的故障回滚与测试体系；当前只完成了其中一部分基础回滚和验证脚本。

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
- [x] 让服务端运行最小 WireGuard 中继面，并在启动、注册和出口切换时同步 relay peer 与 exit tunnel 相关配置和运行态

### 一期剩余工作

下面按当前实际实施顺序排列，而不是按最初拆分顺序排列。

- [x] 服务端 WireGuard 中继面的异常恢复与清理回滚已阶段性完成
	当前已补上启动前 stale 节点清理、残留 relay 接口清理后重试、relay 地址设置失败时的 peer 回滚、relay sync 失败时的 runtime 快照回滚，以及 forwarding ownership 启动/关闭路径的故障注入测试；并增加了单机 server 重启残留现场实验脚本。该方向先按阶段性完成收口，暂不继续扩散设备状态接管等后续增强。
- [x] 多出口 direct-tunnel 实现的命名、恢复逻辑和兼容层边界已阶段性完成
	当前已将 selected-exit tunnel 与 hosted-exit tunnel 的运行态、回滚和持久化快照拆分，并保留对旧 combined tunnel state 的兼容读取；agent 内部的 direct-tunnel 旧命名也已收敛到 selected/hosted tunnel 语义，并补上了 client/exit 双侧异常恢复实验脚本验证。该方向先按阶段性完成收口，暂不继续扩散持久化兼容层历史命名等后续增强。
- [x] 将当前 shutdown 清理扩展为覆盖 DNS、路由、NAT、TUN 的完整反向回滚
	当前 agent 已把 DNS、路由、selected-exit tunnel、hosted-exit tunnel、overlay TUN、FORWARD/NAT 与 forwarding 纳入统一 cleanupRuntime 路径，既覆盖正常 shutdown，也覆盖基于本地 state 的启动恢复清理；路由快照在清空后不再保留空壳元数据。
- [x] 将本地 state 从当前仅保存路由快照扩展为可保存路由、NAT、DNS 的恢复元数据
	当前本地 state 已新增 DNS snapshot，并继续持久化 exit 服务恢复信息；agent 启动时会在存在 route snapshot、exit service snapshot 或 DNS snapshot 时触发恢复清理。
- [x] 实现 `status` 或类似调试命令，方便查看本地节点状态
	当前已提供 `agent status -config client.yaml`，直接读取本地配置和 state 文件，输出节点身份、配置版本、selected exit，以及 route/DNS/exit service 恢复快照摘要；该命令不依赖控制面在线。
- [x] 实现 `agent down` 命令，支持主动下线和清理本地网络状态
	当前已提供 `agent down -config client.yaml`；该命令会尝试主动注销当前节点，并清理本地 route/DNS/tunnel/NAT/FORWARD 等运行态。若控制面不可达或注销失败，则保留注册身份，只清理本地运行态。
- [x] 支持 Linux 上以 systemd 方式运行
	当前仓库已提供 [deploy/systemd](deploy/systemd) 下的 Linux `systemd` unit 模板，以及 [docs/systemd.md](docs/systemd.md) 中的安装、启停和日志查看说明；agent 单元已接入 `ExecStop=... agent down ...` 的主动下线语义。
- [ ] 实现 Windows 平台具体网络层，而不是当前的占位平台接口
- [ ] 接入 Wintun，实现 Windows 普通客户端接入
- [ ] 实现 Windows 覆盖网路由安装
- [ ] 验证 Windows 普通客户端通过 Linux 出口节点访问公网
- [ ] 补充 Windows 客户端验证清单
- [ ] 支持 Windows 上以 service 方式运行
- [ ] 将控制面现有节点状态枚举和心跳时间戳落实为状态老化逻辑，区分 healthy、unhealthy、stale
- [ ] 在控制面当前全局递增 `config_version` 基础上补充更完整的配置版本和变更原因记录
- [ ] 补充服务端和客户端单元测试
- [ ] 补充控制面 API 的集成测试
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

后续工作的重心非常明确：先把当前 Linux 数据面和 direct-tunnel 多出口路径做稳，再补 Windows 普通客户端。