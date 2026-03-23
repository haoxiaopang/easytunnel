# 多出口并发 relay 数据面设计草案

本文档用于拆解当前“单 relay WireGuard 设备 + peer AllowedIPs 分流”模型的根本限制，并给出一期可落地的多出口并发演进方案。

## 1. 当前模型的问题

当前服务端 relay 的核心做法是：

1. 所有节点都挂在同一个 WireGuard relay 设备上。
2. 普通 overlay 流量通过各节点的 `/32` AllowedIPs 转发。
3. 当某个 exit 节点被激活时，relay 把 `0.0.0.0/1` 和 `128.0.0.0/1` 追加到该 exit peer 的 AllowedIPs。
4. relay 再通过按客户端源地址安装的策略路由，把该客户端的默认流量引到同一个 relay 设备。

这套模型的问题不是“清理不够干净”，而是“所有权模型本身冲突”：

1. 在同一个 WireGuard 设备里，默认路由前缀最终只能由一个 exit peer 持有。
2. 一旦两个不同 exit 节点同时要接收默认流量，就会出现 peer AllowedIPs 重叠。
3. 这意味着冲突不是偶发异常，而是当前数据面模型的结构性上限。

因此，继续在现有单 relay 设备上补回滚、补冲突处理，只能让失败更安全，不能让多出口并发真正成立。

## 2. 设计目标

本设计只解决一期需要的“多客户端可同时选择不同 Linux exit 节点”问题，不扩展到二期能力。

目标：

1. 多个客户端可以同时选择不同 exit 节点。
2. 保留当前星型拓扑，所有流量仍允许经 VPS relay。
3. 不引入 NAT 穿透。
4. 尽量复用当前 agent 的单接口模型，避免一次性重写 Linux 数据面。
5. 保留当前单出口模式下的验证路径与回滚思路。

非目标：

1. 不在本次设计里解决策略出网、多出口权重或按域名/目的地址选路。
2. 不在本次设计里引入 P2P 或 DERP。
3. 不要求 Windows 在本阶段就支持 exit 节点角色。

## 3. 总体方案

核心思路：把“基础 overlay 接入面”和“exit 转发面”拆成两类 relay 附着点，避免让多个 exit 节点在同一个 WireGuard peer 表里争抢默认路由前缀。

### 3.1 基础 overlay relay 保持单实例

保留当前基础 relay：

1. VPS 上继续保留一个全局 overlay relay 设备。
2. 所有节点都继续通过它完成注册后的基础 overlay 接入。
3. 这个 relay 只负责 overlay `/32` 节点互通，不再承担“哪个 exit 节点拥有默认路由前缀”的职责。

新的所有权约束：

1. 服务端基础 relay peer 只拥有各节点的 overlay `/32`。
2. 客户端基础 relay peer 只拥有 overlay CIDR、relay 保底路由相关前缀，以及控制面要求的基础路由。
3. 基础 relay 不再承载默认路由分流语义。

### 3.2 为每个已激活 exit 节点创建独立 exit relay

当某个 exit 节点至少被一个客户端选中时，在 VPS 上为这个 exit 节点创建一个独立的 exit relay 实例：

1. 每个 exit relay 拥有自己的 WireGuard 私钥、公钥、监听端口和接口名。
2. 每个 exit relay 只服务一个 exit 节点，但可以服务多个选择该 exit 的客户端。
3. 不同 exit relay 之间彼此隔离，因此都可以独立持有 `0.0.0.0/1` 和 `128.0.0.0/1`。

这样做之后，默认路由前缀的“所有权”被限制在单个 exit relay 实例内部，不再在全局 peer 表里冲突。

### 3.3 客户端维持单本地接口，增加一个专用 exit peer

客户端侧尽量不新增第二个 TUN 设备，而是在现有 WireGuard 接口上增加一个“专用 exit peer”：

1. 基础 overlay peer 继续指向全局 overlay relay。
2. 当客户端选择某个 exit 节点时，控制面额外下发一个 exit peer。
3. 这个 exit peer 指向对应 exit relay 的公网 endpoint 和公钥。
4. 这个 exit peer 的 AllowedIPs 持有 `0.0.0.0/1` 与 `128.0.0.0/1`。

这样客户端的所有权模型变成：

1. overlay 流量 -> 基础 relay peer
2. 默认路由流量 -> 专用 exit peer

由于两类前缀不再重叠，客户端本地仍可维持单接口模型。

### 3.4 exit 节点通过专用 exit relay 接收待转发流量

对于作为出口的 Linux 节点：

1. 仍保留基础 overlay peer，用于覆盖网互通和返回路径。
2. 控制面为其下发一个“被托管的 exit relay 附着配置”。
3. 该配置把 exit 节点接入与自己对应的 exit relay。
4. 服务端在该 exit relay 的 peer 表中，把 exit 节点设为默认流量接收方，把所选客户端设为其 `/32` peer。

因此，客户端的默认流量路径变成：

1. client -> 对应 exit relay -> 目标 exit 节点 -> 公网

而非出口流量与返回 overlay 流量仍可继续经过基础 overlay relay。

## 4. 新的数据面所有权模型

### 4.1 服务端所有权

基础 overlay relay：

1. 拥有所有节点的 overlay `/32` peer。
2. 不拥有默认路由前缀。
3. 不再按“当前唯一激活 exit 节点”修改 peer AllowedIPs。

每个 exit relay：

1. 只拥有一个 exit 节点 peer。
2. 拥有一组选择该 exit 的客户端 `/32` peer。
3. 该 exit 节点 peer 独占 `0.0.0.0/1` 和 `128.0.0.0/1`。
4. 客户端 peer 只拥有各自 overlay `/32`。

### 4.2 客户端所有权

基础 overlay peer：

1. 拥有 overlay CIDR。
2. 继续承担节点互访和到 relay 的基础数据面。

选中的 exit peer：

1. 只在当前客户端启用 exit 时存在。
2. 持有 `0.0.0.0/1` 与 `128.0.0.0/1`。
3. 不拥有 overlay CIDR。

### 4.3 exit 节点所有权

基础 overlay peer：

1. 继续承担 overlay 网络互通。
2. 可继续作为返回流量的基础路径。

专用 exit relay peer：

1. 只承担“来自选中客户端的待出网流量”接收。
2. 不再在同一个 peer 上持有全局 overlay CIDR。
3. 其生命周期由“当前是否仍有客户端选择该 exit 节点”决定。

## 5. 控制面下发结构调整

当前 `ConfigResponse` 只有一个通用 `wireguard` 设备配置，表达能力不够。新模型建议拆成“基础 overlay 配置”和“可选 exit 附着配置”。

建议新增模型：

```go
type OverlayWireGuardConfig struct {
    InterfaceName string                `json:"interface_name,omitempty"`
    ListenPort    int                   `json:"listen_port,omitempty"`
    MTU           int                   `json:"mtu,omitempty"`
    Peers         []WireGuardPeerConfig `json:"peers"`
}

type ExitRelayAttachment struct {
    TunnelID            string   `json:"tunnel_id"`
    ExitNodeID          string   `json:"exit_node_id"`
    RelayEndpoint       string   `json:"relay_endpoint"`
    RelayPublicKey      string   `json:"relay_public_key"`
    AllowedIPs          []string `json:"allowed_ips"`
    PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
}

type HostedExitRelayAttachment struct {
    TunnelID            string `json:"tunnel_id"`
    RelayEndpoint       string `json:"relay_endpoint"`
    RelayPublicKey      string `json:"relay_public_key"`
    PersistentKeepalive int    `json:"persistent_keepalive,omitempty"`
}
```

然后把 `ConfigResponse` 调整为：

```go
type ConfigResponse struct {
    Version                 int64                       `json:"version"`
    Self                    Node                        `json:"self"`
    Relay                   RelayInfo                   `json:"relay"`
    Peers                   []PeerInfo                  `json:"peers"`
    OverlayWireGuard        *OverlayWireGuardConfig     `json:"overlay_wireguard,omitempty"`
    SelectedExitAttachment  *ExitRelayAttachment        `json:"selected_exit_attachment,omitempty"`
    HostedExitAttachments   []HostedExitRelayAttachment `json:"hosted_exit_attachments,omitempty"`
    ExitNodes               []PeerInfo                  `json:"exit_nodes"`
    SelectedExitNodeID      string                      `json:"selected_exit_node_id,omitempty"`
    Routes                  []RouteSpec                 `json:"routes"`
    DNSMode                 string                      `json:"dns_mode"`
    DNSServers              []string                    `json:"dns_servers,omitempty"`
}
```

语义如下：

1. `overlay_wireguard` 始终描述基础 overlay 接入。
2. `selected_exit_attachment` 只发给当前启用了 exit 的客户端。
3. `hosted_exit_attachments` 只发给承担 exit 角色的节点，表示它目前需要接入哪些 exit relay。

一期内如果只允许“一个 exit 节点对应一个 exit relay 实例”，那么 `hosted_exit_attachments` 大多数时候长度为 0 或 1，但结构上不再卡死在单实例模型里。

## 6. 服务端组件重构建议

当前 `RelayManager` 同时做了三件事：

1. 管基础 overlay relay。
2. 管 exit peer AllowedIPs 分流。
3. 管按客户端源地址安装的 exit 策略路由。

新模型建议拆成两个组件：

1. `OverlayRelayManager`
职责：只维护基础 overlay relay peer。

2. `ExitRelayPool`
职责：
   - 按 exit 节点生命周期创建/销毁独立 exit relay
   - 将客户端与 exit 节点映射同步到对应实例
   - 负责实例级别的启动、回滚、清理和状态上报

`ExitRelayPool` 每个实例维护：

1. exit 节点 ID
2. relay 私钥、公钥、监听端口
3. 当前附着客户端集合
4. 当前接口状态
5. 启动失败或回落状态

这样做之后，当前 `ErrExitNodeConflict` 的含义会变化：

1. 在新模型里，“不同客户端同时选择不同 exit 节点”不再是冲突。
2. 真正的冲突应改为“同一个 tunnel_id 的资源分配冲突”或“实例状态不一致”。

## 7. 路由与策略规则的变化

当前 relay 依赖“按客户端源地址安装策略路由”，把默认流量导向同一个 relay 设备。

新模型下：

1. 基础 overlay relay 不再维护 exit 策略路由。
2. 每个 exit relay 实例只需要最小的本地转发表与 forwarding 能力。
3. 如果 exit relay 设备本身已通过 peer AllowedIPs 把默认流量转向对应 exit 节点，则不必继续复用当前“全局 20000+ table”的单实例逻辑。

因此，当前这一类全局资源应从“共享表号区间”改为“实例私有资源”：

1. 接口名按实例生成。
2. 监听端口按实例分配。
3. 如仍需策略路由，表号也按实例分配并记录在实例状态中。

## 8. 迁移步骤

建议按下面顺序实现，避免一次性重写：

### Phase 1

1. 在控制面层引入新的配置结构，但暂时仍只下发基础 overlay 配置。
2. 保持旧字段兼容一段时间，agent 先学会识别新字段。

### Phase 2

1. 把服务端 relay 拆成 `OverlayRelayManager` 与 `ExitRelayPool`。
2. 为单个 exit 节点跑通“一个独立 exit relay 实例 + 一个客户端”的最小闭环。

### Phase 3

1. 支持同一个 exit relay 实例下挂多个客户端。
2. 复用当前 exit-node-lab 思路，新增“两个客户端选择同一个 exit 节点”的验证脚本。

### Phase 4

1. 支持两个不同 exit 节点各自创建实例。
2. 替换当前 conflict fallback 脚本，新增真正的“多 exit 并发”验证脚本。

### Phase 5

1. 删除旧的“单 relay 设备 + conflict 拒绝”路径。
2. 保留安全回落逻辑，但把它降级为实例级异常恢复，而不是全局模型兜底。

## 9. 对现有代码的直接影响

预计至少会影响下面这些位置：

1. `internal/model/types.go`
需要新增 overlay/exit 分离后的配置结构。

2. `internal/control/server/store.go`
需要从“全局唯一激活 exit 节点”视角，改为“按 exit 节点聚合客户端集合”视角。

3. `internal/control/server/relay.go`
需要拆分为 overlay relay 管理与 exit relay 实例池管理。

4. `internal/agent/agent.go`
需要支持在现有接口上维护基础 overlay peer 和可选 exit peer，或在平台约束下退化为双接口模式。

5. `scripts/exit-node-lab.sh`
需要补一个“同 exit 多客户端”场景。

6. `scripts/relay-conflict-lab.sh`
需要在新模型完成后重写为“多 exit 并发成功”脚本，而不是继续验证 conflict fallback。

## 10. 一期建议的实现边界

为了控制复杂度，一期建议保持下面这些约束：

1. 一个客户端同一时间最多只能选一个 exit 节点。
2. 一个 exit 节点在 VPS 上最多对应一个 exit relay 实例。
3. exit relay 实例按需创建，无客户端引用时可被回收。
4. 返回流量优先允许继续走基础 overlay relay，先不追求严格对称路径。
5. Windows 先只消费基础 overlay 配置，不参与 exit relay。

## 11. 当前结论

当前最可行的一期多出口并发方案，不是继续扩展单 relay 设备上的 AllowedIPs 分流，而是：

1. 保留一个稳定的基础 overlay relay。
2. 为每个已激活 exit 节点创建独立的 exit relay 实例。
3. 让客户端在现有本地 WireGuard 接口上同时持有“overlay peer”和“专用 exit peer”。
4. 把默认路由所有权从“全局唯一 peer”改成“实例内部独占”。

这样既能消除当前结构性冲突，也能尽量复用现有 agent、路由回滚和实验脚本的实现基础。