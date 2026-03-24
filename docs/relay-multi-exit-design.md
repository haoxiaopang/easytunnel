# 多出口并发设计：基础 WireGuard Overlay + Client/Exit 直连 IP Tunnel

本文档用于替换之前“基础 overlay WG 之外再叠一层 attachment WG relay”的实验设计，收敛到当前更简单、边界更清晰的数据面路线：

1. 继续保留一层基础 WireGuard overlay。
2. client 与 selected exit 在这层 overlay 之上直接建立 IP tunnel。
3. server 只承担控制面与基础 overlay relay，不再参与 client 到 exit 的第二层数据面转发。

## 1. 为什么要放弃两层 WG 链路

之前的实验方向是：

1. 所有节点先通过基础 overlay WireGuard 接入 VPS relay。
2. 当 client 选择某个 exit 时，再为这个 exit 创建一条独立的 attachment WG relay 实例。
3. client 通过第二条 WG 链路把默认流量送到 server。
4. server 再把这批流量继续转给目标 exit 节点。

这个模型的问题已经在实验中充分暴露：

1. server 需要同时管理基础 overlay WG 和第二层 attachment WG。
2. server 还要为每个 client/source 维护额外的策略路由与转发状态。
3. attachment 的控制面字段下发成功，不等于 server 侧的继续转发天然成立。
4. 一旦监听 namespace、endpoint 暴露、策略路由或实例生命周期有任何一处不一致，整条链路就会失败。

结果是：

1. 数据面职责过于分散。
2. server 被迫承担本不该承担的 client 到 exit 的第二次转发。
3. 多出口实验复杂度远高于目标收益。

因此，当前设计明确删除“第二层 WG attachment relay 是多出口主路径”的思路。

## 2. 当前目标

当前多出口实验只解决下面这个问题：

1. 多个 client 可以同时选择不同 Linux exit 节点。
2. 所有节点仍然先接入同一个基础 overlay。
3. client 到 selected exit 的默认出网路径建立在已有 overlay 连通性之上。
4. server 不再负责 client 到 exit 的额外数据面转发。

非目标保持不变：

1. 不做 NAT 穿透。
2. 不做 P2P 或 DERP。
3. 不支持 Windows 作为 exit 节点。
4. 不引入按域名、按目标地址或权重的复杂策略选路。

## 3. 新的总体方案

核心思路是把数据面拆成两层，但只有一层是 WireGuard：

1. 第一层：基础 WireGuard overlay。
2. 第二层：client 与 selected exit 之间的点对点 IP tunnel。

这两层的关系不是“再造一条 WG 网络”，而是：

1. 基础 overlay 提供 client 与 exit 的三层可达性。
2. IP tunnel 只把“默认出网流量”从 client 导到 selected exit。
3. exit 在 tunnel 出口侧完成 forwarding 与 NAT。

## 4. 各组件职责

### 4.1 Server

server 只保留两类职责：

1. 控制面：注册、心跳、配置版本、出口节点选择。
2. 基础 overlay relay：维持所有节点的 overlay `/32` 可达。

server 不再承担：

1. 第二层 WG attachment 监听。
2. client 默认流量在 server 本地的二次分流。
3. 把 client 的默认流量再转交给 selected exit 的实验转发链路。

### 4.2 Client

client 保留当前的 `easytunnel0` 作为基础 overlay 接口。

当启用 exit 时：

1. client 根据控制面下发的 `selected_exit_tunnel` 创建一条 IP tunnel。
2. 这条 tunnel 的外层对端是 selected exit 的 overlay IP。
3. 默认路由切到这条 tunnel，而不是继续让默认流量只走 `easytunnel0`。
4. 到 relay 控制面公网地址的保底物理路由仍然保留。

### 4.3 Exit 节点

exit 节点同样保留基础 overlay 接口。

当有 client 选择它时：

1. exit 根据 `hosted_exit_tunnels` 创建对应的 IP tunnel。
2. 每条 tunnel 对应一个 client-exit 对。
3. exit 对这些 tunnel 接口写入 forwarding 与 NAT 规则。
4. tunnel 入站流量最终经 exit 的公网接口真实出网。

## 5. 路径语义

### 5.1 普通 overlay 通信

普通节点互访仍然是：

1. client A -> overlay WG -> server relay -> overlay WG -> node B

这条路径不依赖 exit tunnel。

### 5.2 默认出网流量

启用 exit 后，默认出网流量变成：

1. client 默认路由进入 selected exit tunnel。
2. 这条 tunnel 的外层报文通过基础 overlay WG 到达 selected exit。
3. exit 从 tunnel 里解出内层 IP 包。
4. exit 对内层包做 forwarding + NAT，并从自己的公网接口发出。

也就是说，server 只转发 tunnel 的外层 overlay 报文，不理解 tunnel 内层流量。

## 6. 控制面结构

当前控制面已经开始向这个方向收敛，关键字段是：

```go
type SelectedExitTunnel struct {
    TunnelID        string   `json:"tunnel_id"`
    ExitNodeID      string   `json:"exit_node_id"`
    InterfaceName   string   `json:"interface_name,omitempty"`
    PeerVirtualIP   string   `json:"peer_virtual_ip"`
    LocalTunnelCIDR string   `json:"local_tunnel_cidr,omitempty"`
    PeerTunnelCIDR  string   `json:"peer_tunnel_cidr,omitempty"`
    RouteCIDRs      []string `json:"route_cidrs,omitempty"`
}

type HostedExitTunnel struct {
    TunnelID        string   `json:"tunnel_id"`
    InterfaceName   string   `json:"interface_name,omitempty"`
    PeerVirtualIP   string   `json:"peer_virtual_ip"`
    LocalTunnelCIDR string   `json:"local_tunnel_cidr,omitempty"`
    PeerTunnelCIDR  string   `json:"peer_tunnel_cidr,omitempty"`
    ClientCIDRs     []string `json:"client_cidrs,omitempty"`
}
```

在 `ConfigResponse` 中，它们的语义是：

1. `overlay_wireguard`：基础 overlay 接入配置。
2. `selected_exit_tunnel`：只发给启用了 exit 的 client。
3. `hosted_exit_tunnels`：只发给被选中的 exit 节点。

旧的 `selected_exit_attachment` 与 `hosted_exit_attachments` 已经从当前主模型和主流程中移除；它们只属于历史设计，不再是当前多出口主设计的一部分。

## 7. 为什么这条路线更合理

相比“双层 WG attachment relay”，当前路线有几个明显优势：

1. server 数据面职责明显更小，只保留基础 overlay relay。
2. client 到 exit 的路径建立在已有 overlay 连通性之上，不再额外引入第二层 WG 实例。
3. 多出口并发不再依赖 server 本地的 per-exit 监听端口、实例 socket 暴露和策略路由拼装。
4. NAT/FORWARD 逻辑全部收敛到真正负责出网的 exit 节点，更符合语义。
5. 故障定位更直接：问题只会落在 overlay 可达性、tunnel 参数、client 默认路由，或者 exit 的 NAT/FORWARD 上。

## 8. 当前实现状态

截至当前代码状态：

1. 单出口稳定路径仍然保留，并且 `scripts/exit-node-lab.sh` 已重新验证通过。
2. 多出口实现已经完成从“双层 WG attachment”到“overlay + IP tunnel”的切换。
3. `scripts/multi-exit-lab.sh` 已经可以验证 overlay 连通性、selected exit overlay 可达性、默认路由切换、exit 侧 NAT/FORWARD，以及两个不同出口的真实 HTTP 出网。
4. server 侧历史 experimental per-exit WG relay、监听 namespace 和实验策略路由过渡层已经从主实现中删除。
5. server 当前只同步基础 overlay relay peers 和 direct-tunnel 相关配置增强，不再维护单出口兼容策略路由，也不再暴露对应的路由计数状态。

当前服务端可见运行状态已经收敛为：

1. `mode`
2. `reason`
3. `applied_peer_count`
4. `exit_instance_count`
5. `forwarding_managed`

这与当前实现边界一致：server 只需要表达 overlay relay 是否正常、当前管理了多少 peer、是否存在 exit tunnel 运行态实例，以及是否介入了 forwarding 管理；它不再追踪历史兼容路由层的计数。

因此，当前文档结论应当明确为：

1. 单出口：稳定能力。
2. 多出口 direct tunnel：实验能力。
3. 旧 attachment relay：废弃方向，不再继续作为目标架构推进。

## 9. 后续落地步骤

后续实现建议按下面顺序推进：

1. 继续收敛控制面与 agent 内部的历史兼容命名，减少维护成本。
2. 控制面继续以 `selected_exit_tunnel` 与 `hosted_exit_tunnels` 为唯一的多出口参数下发语义。
3. 补齐 shutdown 回滚、异常恢复和持久化恢复，尤其是 tunnel、默认路由与 NAT/FORWARD 的恢复一致性。
4. 继续扩展多出口实验脚本和回归验证，覆盖更多异常路径与恢复路径。
5. 验证两类结果持续成立：
   - client 到 selected exit 的 overlay 可达性
   - client 经不同 exit 的真实公网出网源地址

## 10. 结论

当前多出口设计的主线已经明确：

1. 保留一层基础 WireGuard overlay。
2. client 与 selected exit 在这层 overlay 上直接建立 IP tunnel。
3. server 退出 client 到 exit 的实验数据面，只保留 overlay relay 与控制面。

这是当前代码和实验结果下最简单、最可维护、也最符合数据面职责分离的路线。