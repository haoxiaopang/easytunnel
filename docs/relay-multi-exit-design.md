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
    TunnelID            string   `json:"tunnel_id"`
    RelayEndpoint       string   `json:"relay_endpoint"`
    RelayPublicKey      string   `json:"relay_public_key"`
    AllowedIPs          []string `json:"allowed_ips,omitempty"`
    PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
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

## 5.1 当前实现验证结论

截至当前代码状态，下面几点已经被实际验证或证伪：

1. 单实例真实出网可以稳定恢复，但恢复方式是继续沿用旧的单 relay 数据面，而不是 attachment 数据面。
2. `selected_exit_attachment` 和 `hosted_exit_attachments` 的下发与 agent 侧消费逻辑已经具备，但这还不等于服务端多实例转发链路已经成立。
3. 现有实验表明，客户端默认流量进入专用 exit relay 实例接口后，服务端并不会自然再把这批流量转发到 overlay relay 或 exit 节点；仅靠“按客户端源地址把默认路由表指到某张 WireGuard 接口”不足以完成这段转发。
4. 因此，多实例并发的下一个实现重点不再是继续扩展 attachment 字段，而是明确服务端在“attachment 入站 -> exit 节点出站”之间到底采用哪种转发机制，并为此补充端到端验证脚本。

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

## 7.1 服务端转发方案对比

当前真实验证已经说明一个关键事实：

1. 客户端可以拿到 `selected_exit_attachment`。
2. 出口节点可以拿到 `hosted_exit_attachments`。
3. 但这并不自动等于“客户端默认流量进入 exit relay 实例后，服务端就能继续把它转发到选中的 exit 节点”。

换句话说，多实例当前真正缺的是“服务端 attachment 入站后的继续转发机制”。

下面给出两个候选方案。

### 方案 A：保留 overlay relay 作为实际转发面，exit relay 只负责入口分流

思路：

1. 客户端默认流量先进入对应的 exit relay 实例。
2. 服务端再把这批流量重新导回基础 overlay relay。
3. 最终仍由基础 overlay relay 上的 exit peer AllowedIPs 把默认流量送给目标 exit 节点。

优点：

1. 尽量复用现有单实例已验证通过的“overlay relay -> exit 节点”路径。
2. 出口节点侧无需理解新的服务端内部转发结构。
3. NAT、FORWARD、回滚逻辑大部分仍可沿用当前单实例模型。

缺点：

1. 服务端需要完成一次明确的“实例入口 -> overlay relay”跨接口转发，而这正是当前实验没有自然成立的部分。
2. 如果仍试图仅靠“按源地址把默认路由表指到某张 WireGuard 接口”完成这一步，内核会出现当前已经观察到的不可达或跨设备错误。
3. 从模型上看，它仍然把真正的默认流量所有权保留在基础 overlay relay 上，多实例与单实例的边界会变得不够干净。

适用性判断：

1. 适合作为“快速恢复多实例实验”的过渡方案。
2. 不适合作为长期终态，因为 exit relay 实例最终只承担了入口分类，而没有真正承担完整数据面职责。

### 方案 B：让每个 exit relay 实例成为完整的服务端转发面

思路：

1. 客户端默认流量进入对应 exit relay 实例。
2. 服务端把该实例视为完整的转发表单元，而不是入口打标器。
3. 该实例内部显式维护“客户端源地址 -> 目标 exit 节点”所需的转发路径，并把默认流量直接送给该实例里的 exit 节点 peer。

优点：

1. 数据面职责与设计目标一致：每个 exit relay 实例真正独立承担一个 exit 节点的默认流量转发。
2. 多个 exit 节点之间的状态和流量边界更清晰，不必再把默认前缀所有权借回基础 overlay relay。
3. 后续做实例级清理、失败回滚和多-exit 并发验证时，边界更明确。

缺点：

1. 需要补齐服务端在实例内部的显式转发机制，不能再依赖当前单 relay 的源策略路由套路。
2. 需要重新定义“一个实例要怎样把客户端入站流量送到 exit 节点 peer”，实现复杂度更高。
3. 实验脚本和回滚逻辑都需要围绕新实例模型再补一轮验证。

适用性判断：

1. 这是更符合当前设计文档长期方向的方案。
2. 一旦开始实现，就不应再把“单实例旧路径”和“多实例新路径”混在同一条服务端默认转发逻辑里。

## 7.2 当前建议

基于当前代码和实验结果，建议采用下面的落地策略：

1. 单实例继续保留已验证通过的旧单-relay 数据面，作为稳定基线。
2. 多实例服务端转发链路按方案 B 单独推进，不再尝试把 attachment 入站流量重新绕回当前单实例的 overlay relay 转发套路。
3. 在方案 B 真正打通前，`selected_exit_attachment` / `hosted_exit_attachments` 只视为实验能力，不视为稳定能力。

这样做的原因很直接：

1. 当前单实例已经恢复并重新验证通过。
2. 当前多实例真正缺的是服务端 attachment 入站后的继续转发，而不是字段、实例状态或 agent 消费逻辑。
3. 如果继续在单实例旧逻辑上叠补丁，只会再次把“实验路径”和“稳定路径”搅在一起。

## 7.3 方案 B 的最小实现步骤

为了让方案 B 进入真正可验证的实现阶段，建议按下面顺序推进，而不是一次性重写整个 relay 逻辑。

### Step 1：冻结单实例稳定路径

目标：

1. 单实例继续沿用已验证通过的旧单-relay 数据面。
2. 多实例实验逻辑不得再影响单实例真实出网验证。

具体要求：

1. 当活动 exit 节点数小于等于 1 时，客户端与出口节点都不应依赖 attachment 数据面才能完成真实出网。
2. `selected_exit_attachment` / `hosted_exit_attachments` 在单实例场景下只允许作为实验结构存在，不能成为稳定路径前提。

### Step 2：让 exit relay 实例只承担实例内路由，不再回借基础 overlay relay 的默认前缀职责

目标：

1. 基础 overlay relay 只保留 overlay `/32` 和单实例兼容职责。
2. 多实例场景下，每个 exit relay 实例内部要明确持有完整默认流量转发职责。

具体要求：

1. 多实例激活时，不再指望基础 overlay relay 替实例承担默认前缀所有权。
2. 服务端必须为“attachment 入站 -> 实例内 exit peer”补一条显式成立的 forwarding/route 机制。

### Step 3：为实例内转发建立独立的服务端机制

目标：

1. 客户端默认流量进入某个 exit relay 实例后，服务端必须能够把它继续送给该实例里的 exit 节点 peer。
2. 这一步不应再复用当前单-relay 的“按客户端源地址把默认路由表指到基础 overlay relay 接口”逻辑。

可接受的实现特征：

1. 实例级独立转发表或明确的实例级策略路由。
2. 明确的实例级 forwarding 规则与回滚点。
3. 服务端可以对某个 exit relay 实例单独失败、单独清理，而不影响其它实例或单实例稳定路径。

### Step 4：在实例级别补验证，而不是先做全量并发

目标：

1. 先验证“一个 exit relay 实例 + 一个客户端”在新方案 B 下真正通过 attachment 数据面出网。
2. 验证通过后，再扩到“同一 exit 多客户端”。
3. 最后再扩到“不同 exit 并发”。

建议顺序：

1. 单实例旧路径保持通过。
2. 新增一个 attachment-only 单实例实验脚本或模式，专门验证方案 B 的实例内转发。
3. 新 attachment-only 单实例通过后，再继续双 client / 双 exit。

## 7.4 relay.go 中需要替换或冻结的现有路径

当前 `internal/control/server/relay.go` 里，下面这些路径在方案 B 落地时需要明确处理：

1. `selectedExitAttachmentLocked(...)`
当前角色：
    - 控制客户端是否拿到 `selected_exit_attachment`
当前建议：
    - 单实例继续冻结为兼容模式
    - 多实例时才进入方案 B 的真实 attachment 数据面

2. `hostedExitAttachmentsLocked(...)`
当前角色：
    - 给出口节点返回 `hosted_exit_attachments`
当前建议：
    - 保留结构与下发逻辑
    - 但其正确性必须绑定到实例级服务端转发已经成立，而不是只看字段是否存在

3. `buildDesiredExitRoutes(...)`
当前角色：
    - 仍然沿用旧的“客户端源地址 -> 默认路由表”思路
当前建议：
    - 这是方案 B 里最应该被替换的函数之一
    - 不能再把它仅当作“生成一批默认路由表项”的 helper
    - 应该改造成“生成实例级 forwarding/runtime 需求”的入口，或者直接被新的实例级转发组件取代

4. `replaceExitRoutes(...)` / `installExitRoute(...)` / `restoreExitRoutes(...)`
当前角色：
    - 维护旧模型下的源策略默认路由
当前建议：
    - 单实例兼容路径可继续保留
    - 多实例方案 B 不应继续把它们作为核心数据面机制
    - 它们要么降级为兼容路径，要么被新的实例级 forwarding 逻辑替代

5. `RelayPeers()` 与基础 overlay peer AllowedIPs 生成逻辑
当前角色：
    - 决定基础 overlay relay 是否为某个 exit 节点持有默认前缀
当前建议：
    - 单实例兼容路径保留
    - 多实例方案 B 中，这里不应再承担实例默认前缀职责

## 7.5 下一轮代码实现的最小边界

下一轮如果开始动代码，建议只做下面这些事情，不要超范围：

1. 不改动单实例稳定路径的已验证行为。
2. 不追求立刻打通“双 client / 双 exit”。
3. 先在服务端为“多实例 attachment-only 单实例实验”建立一条独立可验证的 forwarding 机制。
4. 先让一个客户端通过一个 exit relay 实例真正走方案 B 出网，再继续扩容。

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