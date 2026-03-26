package agent

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
	"easytunnel/internal/route"
	"easytunnel/internal/state"
)

type StatusReport struct {
	ConfigPath string
	StatePath  string
	Config     *config.ClientConfig
	LocalState *state.LocalState
}

func LoadStatus(configPath string) (*StatusReport, error) {
	cfg, err := config.LoadClientConfig(configPath)
	if err != nil {
		return nil, err
	}
	localState, err := state.New(cfg.StatePath).Load()
	if err != nil {
		return nil, err
	}
	return &StatusReport{ConfigPath: configPath, StatePath: cfg.StatePath, Config: cfg, LocalState: localState}, nil
}

func (r *StatusReport) FormatText() string {
	if r == nil {
		return ""
	}
	var out bytes.Buffer
	tw := tabwriter.NewWriter(&out, 0, 0, 2, ' ', 0)
	writeStatusLine(tw, "config_path", r.ConfigPath)
	writeStatusLine(tw, "state_path", r.StatePath)
	if r.Config != nil {
		writeStatusLine(tw, "control_url", r.Config.ControlURL)
		writeStatusLine(tw, "configured_node_name", strings.TrimSpace(r.Config.NodeName))
		writeStatusLine(tw, "configured_role", strings.TrimSpace(r.Config.Role))
		writeStatusLine(tw, "configured_platform", strings.TrimSpace(r.Config.Platform))
		writeStatusLine(tw, "preferred_exit_node", emptyFallback(strings.TrimSpace(r.Config.PreferredExitNode)))
		writeStatusLine(tw, "private_key_path", emptyFallback(strings.TrimSpace(r.Config.PrivateKeyPath)))
	}
	localState := r.LocalState
	if localState == nil {
		_ = tw.Flush()
		return out.String()
	}
	writeStatusLine(tw, "node_id", emptyFallback(localState.NodeID))
	writeStatusLine(tw, "virtual_ip", emptyFallback(localState.VirtualIP))
	writeStatusLine(tw, "registered_node_name", emptyFallback(localState.RegisteredNodeName))
	writeStatusLine(tw, "registered_role", emptyFallback(localState.RegisteredRole))
	writeStatusLine(tw, "registered_platform", emptyFallback(localState.RegisteredPlatform))
	writeStatusLine(tw, "advertise_exit", formatBool(localState.RegisteredAdvertiseExit))
	writeStatusLine(tw, "last_received_config_version", fmt.Sprintf("%d", localState.LastReceivedConfigVersion))
	writeStatusLine(tw, "last_applied_config_version", fmt.Sprintf("%d", localState.LastAppliedConfigVersion))
	writeStatusLine(tw, "selected_exit_node_id", emptyFallback(localState.SelectedExitNodeID))
	writeStatusLine(tw, "has_auth_token", formatBool(localState.AuthToken != ""))
	writeStatusLine(tw, "route_snapshot", summarizeRouteSnapshot(localState.RouteSnapshot))
	writeStatusLine(tw, "dns_snapshot", summarizeDNSSnapshot(localState.DNSSnapshot))
	writeStatusLine(tw, "exit_service_snapshot", summarizeExitServiceSnapshot(localState.ExitServiceSnapshot))
	writeStatusLine(tw, "last_config", summarizeLastConfig(localState.LastReceivedConfig))
	_ = tw.Flush()
	return out.String()
}

func writeStatusLine(tw *tabwriter.Writer, key string, value string) {
	_, _ = fmt.Fprintf(tw, "%s\t%s\n", key, value)
}

func emptyFallback(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

func formatBool(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func summarizeDNSSnapshot(snapshot *state.PersistedDNSConfig) string {
	if snapshot == nil {
		return "none"
	}
	mode := strings.TrimSpace(snapshot.Mode)
	if mode == "" {
		mode = "unknown"
	}
	if len(snapshot.Servers) == 0 {
		return fmt.Sprintf("present mode=%s servers=0", mode)
	}
	return fmt.Sprintf("present mode=%s servers=%d [%s]", mode, len(snapshot.Servers), strings.Join(snapshot.Servers, ","))
}

func summarizeExitServiceSnapshot(snapshot *state.PersistedExitServiceSnapshot) string {
	if snapshot == nil {
		return "none"
	}
	selectedCount := len(snapshot.SelectedExitTunnelConfigs)
	hostedCount := len(snapshot.HostedExitTunnelConfigs)
	legacyCount := len(snapshot.ExitTunnelConfigs)
	forwardRules := len(snapshot.ForwardRuleConfigs)
	natCount := len(snapshot.NATConfigs)
	parts := []string{fmt.Sprintf("present selected_tunnels=%d hosted_tunnels=%d forward_rules=%d nat=%d forwarding_managed=%t", selectedCount, hostedCount, forwardRules, natCount, snapshot.ForwardingManaged)}
	if legacyCount > 0 {
		parts = append(parts, fmt.Sprintf("legacy_combined=%d", legacyCount))
	}
	return strings.Join(parts, " ")
}

func summarizeRouteSnapshot(snapshot *route.PersistedSnapshot) string {
	if snapshot == nil {
		return "none"
	}
	parts := []string{fmt.Sprintf("present routes=%d", len(snapshot.AppliedRoutes))}
	if strings.TrimSpace(snapshot.InterfaceName) != "" {
		parts = append(parts, fmt.Sprintf("overlay_if=%s", strings.TrimSpace(snapshot.InterfaceName)))
	}
	if strings.TrimSpace(snapshot.ExitInterfaceName) != "" {
		parts = append(parts, fmt.Sprintf("exit_if=%s", strings.TrimSpace(snapshot.ExitInterfaceName)))
	}
	if strings.TrimSpace(snapshot.ExitGateway) != "" {
		parts = append(parts, fmt.Sprintf("exit_gateway=%s", strings.TrimSpace(snapshot.ExitGateway)))
	}
	if snapshot.DefaultFallback != nil {
		fallback := strings.TrimSpace(snapshot.DefaultFallback.CIDR)
		if fallback == "" {
			fallback = "<unknown>"
		}
		parts = append(parts, fmt.Sprintf("fallback=%s", fallback))
	}
	return strings.Join(parts, " ")
}

func summarizeLastConfig(cfg *model.ConfigResponse) string {
	if cfg == nil {
		return "none"
	}
	parts := []string{fmt.Sprintf("version=%d", cfg.Version)}
	if cfg.OverlayWireGuard != nil && strings.TrimSpace(cfg.OverlayWireGuard.InterfaceName) != "" {
		parts = append(parts, fmt.Sprintf("overlay_if=%s", strings.TrimSpace(cfg.OverlayWireGuard.InterfaceName)))
	}
	if cfg.SelectedExitTunnel != nil && strings.TrimSpace(cfg.SelectedExitTunnel.InterfaceName) != "" {
		parts = append(parts, fmt.Sprintf("selected_tunnel=%s", strings.TrimSpace(cfg.SelectedExitTunnel.InterfaceName)))
	}
	if len(cfg.HostedExitTunnels) > 0 {
		names := make([]string, 0, len(cfg.HostedExitTunnels))
		for _, tunnel := range cfg.HostedExitTunnels {
			if strings.TrimSpace(tunnel.InterfaceName) != "" {
				names = append(names, strings.TrimSpace(tunnel.InterfaceName))
			}
		}
		sort.Strings(names)
		if len(names) > 0 {
			parts = append(parts, fmt.Sprintf("hosted_tunnels=%d [%s]", len(cfg.HostedExitTunnels), strings.Join(names, ",")))
		} else {
			parts = append(parts, fmt.Sprintf("hosted_tunnels=%d", len(cfg.HostedExitTunnels)))
		}
	}
	if len(cfg.Routes) > 0 {
		parts = append(parts, fmt.Sprintf("routes=%d", len(cfg.Routes)))
	}
	if strings.TrimSpace(cfg.SelectedExitNodeID) != "" {
		parts = append(parts, fmt.Sprintf("selected_exit=%s", strings.TrimSpace(cfg.SelectedExitNodeID)))
	}
	if strings.TrimSpace(cfg.DNSMode) != "" {
		parts = append(parts, fmt.Sprintf("dns_mode=%s", strings.TrimSpace(cfg.DNSMode)))
	}
	if len(cfg.DNSServers) > 0 {
		parts = append(parts, fmt.Sprintf("dns_servers=%d [%s]", len(cfg.DNSServers), strings.Join(cfg.DNSServers, ",")))
	}
	return strings.Join(parts, " ")
}
