# EasyTunnel systemd 集成

仓库当前提供两份最小可用的 `systemd` unit 模板：

1. [deploy/systemd/easytunnel-agent@.service](deploy/systemd/easytunnel-agent@.service)
2. [deploy/systemd/easytunnel-server.service](deploy/systemd/easytunnel-server.service)

设计约束：

1. `agent` 继续复用现有 `agent up` / `agent down` 语义。
2. `systemctl stop` 会走 `ExecStop=/usr/local/bin/easytunnel agent down -config ...`，而不是直接杀进程。
3. 配置文件中的 `state_path`、`private_key_path`、`database_path`、`relay_private_key_path` 建议全部改成绝对路径，避免依赖工作目录。
4. 当前 unit 默认以 `root` 运行，因为现阶段仍需要真实创建 WireGuard 设备、安装路由、修改 forwarding 和 iptables 规则。

## 安装路径约定

建议使用下面的目录布局：

1. 二进制：`/usr/local/bin/easytunnel`
2. 服务端配置：`/etc/easytunnel/server.yaml`
3. agent 配置：`/etc/easytunnel/<instance>.yaml`
4. 运行时 state 和私钥：放在 `/var/lib/easytunnel/` 下的绝对路径

示例：

1. `/etc/easytunnel/server.yaml`
2. `/etc/easytunnel/node-a.yaml`
3. `/var/lib/easytunnel/node-a/state.json`
4. `/var/lib/easytunnel/node-a/node.key`

## 安装步骤

1. 安装二进制

```bash
sudo install -m 0755 bin/easytunnel /usr/local/bin/easytunnel
```

2. 准备配置目录

```bash
sudo mkdir -p /etc/easytunnel /var/lib/easytunnel
```

3. 复制 unit 文件

```bash
sudo install -m 0644 deploy/systemd/easytunnel-server.service /etc/systemd/system/easytunnel-server.service
sudo install -m 0644 deploy/systemd/easytunnel-agent@.service /etc/systemd/system/easytunnel-agent@.service
```

4. 重新加载 `systemd`

```bash
sudo systemctl daemon-reload
```

## 启动服务端

```bash
sudo systemctl enable --now easytunnel-server.service
```

查看状态：

```bash
sudo systemctl status easytunnel-server.service
```

查看日志：

```bash
sudo journalctl -u easytunnel-server.service -f
```

## 启动 agent

如果 agent 配置文件是 `/etc/easytunnel/node-a.yaml`，则实例名就是 `node-a`：

```bash
sudo systemctl enable --now easytunnel-agent@node-a.service
```

查看状态：

```bash
sudo systemctl status easytunnel-agent@node-a.service
```

查看日志：

```bash
sudo journalctl -u easytunnel-agent@node-a.service -f
```

## 停止 agent

```bash
sudo systemctl stop easytunnel-agent@node-a.service
```

这会触发：

```bash
/usr/local/bin/easytunnel agent down -config /etc/easytunnel/node-a.yaml
```

也就是说：

1. 会尝试主动向控制面注销节点。
2. 会清理本地 route、DNS、selected/hosted tunnel、overlay TUN、FORWARD/NAT 等运行态。
3. 如果控制面不可达，则仍会清理本地运行态，但保留注册身份，便于后续恢复。

## 当前边界

1. 这套集成当前是最小 `systemd` 运行模板，不包含自动安装脚本或发行版打包。
2. 当前没有 `ExecReload` 语义；配置变更后建议显式执行 `systemctl restart`。
3. Windows service 集成仍未实现。