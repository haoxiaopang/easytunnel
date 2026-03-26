package agent

import (
	"strings"
	"testing"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
	"easytunnel/internal/route"
	"easytunnel/internal/state"
)

func TestSplitPersistedTunnelConfigsPrefersSeparatedFields(t *testing.T) {
	snapshot := &state.PersistedExitServiceSnapshot{
		SelectedExitTunnelConfigs: []state.PersistedIPTunnelConfig{{Name: "ettselected0"}},
		HostedExitTunnelConfigs:   []state.PersistedIPTunnelConfig{{Name: "etxhosted0"}},
		ExitTunnelConfigs:         []state.PersistedIPTunnelConfig{{Name: "legacy0"}},
	}

	selected, hosted, err := splitPersistedTunnelConfigs(snapshot, nil)
	if err != nil {
		t.Fatalf("split persisted tunnel configs: %v", err)
	}
	if len(selected) != 1 || selected[0].Name != "ettselected0" {
		t.Fatalf("unexpected selected tunnel configs: %+v", selected)
	}
	if len(hosted) != 1 || hosted[0].Name != "etxhosted0" {
		t.Fatalf("unexpected hosted tunnel configs: %+v", hosted)
	}
}

func TestSplitPersistedTunnelConfigsSplitsLegacyCombinedSnapshot(t *testing.T) {
	snapshot := &state.PersistedExitServiceSnapshot{
		ExitTunnelConfigs: []state.PersistedIPTunnelConfig{
			{Name: "ettselected0", Local: "10.10.0.2", Remote: "10.10.0.3", AddressCIDR: "100.96.1.1/30"},
			{Name: "etxhosted0", Local: "10.10.0.4", Remote: "10.10.0.5", AddressCIDR: "100.96.2.1/30"},
		},
	}
	cfgResp := &model.ConfigResponse{
		Self: model.Node{VirtualIP: "10.10.0.2"},
		SelectedExitTunnel: &model.SelectedExitTunnel{
			InterfaceName:   "ettselected0",
			PeerVirtualIP:   "10.10.0.3",
			LocalTunnelCIDR: "100.96.1.1/30",
			PeerTunnelCIDR:  "100.96.1.2/30",
		},
	}

	selected, hosted, err := splitPersistedTunnelConfigs(snapshot, cfgResp)
	if err != nil {
		t.Fatalf("split legacy persisted tunnel configs: %v", err)
	}
	if len(selected) != 1 || selected[0].Name != "ettselected0" {
		t.Fatalf("unexpected selected split result: %+v", selected)
	}
	if len(hosted) != 1 || hosted[0].Name != "etxhosted0" {
		t.Fatalf("unexpected hosted split result: %+v", hosted)
	}
}

func TestStatusReportFormatTextSummarizesPersistedState(t *testing.T) {
	report := &StatusReport{
		ConfigPath: "/tmp/client.yaml",
		StatePath:  "/tmp/state.json",
		Config: &config.ClientConfig{
			ControlURL:        "http://127.0.0.1:19483",
			NodeName:          "node-a",
			Platform:          "linux",
			Role:              "client",
			PreferredExitNode: "node-b",
			PrivateKeyPath:    "/tmp/node.key",
		},
		LocalState: &state.LocalState{
			NodeID:                    "node-id-a",
			AuthToken:                 "token-a",
			VirtualIP:                 "10.10.0.11",
			RegisteredNodeName:        "node-a",
			RegisteredRole:            "client",
			RegisteredPlatform:        "linux",
			LastReceivedConfigVersion: 7,
			LastAppliedConfigVersion:  7,
			SelectedExitNodeID:        "node-b-id",
			DNSSnapshot:               &state.PersistedDNSConfig{Mode: "override", Servers: []string{"1.1.1.1", "8.8.8.8"}},
			RouteSnapshot: &route.PersistedSnapshot{
				InterfaceName:     "easytunnel0",
				ExitInterfaceName: "ettnodea0",
				ExitGateway:       "100.96.0.2",
				AppliedRoutes:     []route.PersistedRoute{{CIDR: "0.0.0.0/0", Interface: "ettnodea0", Gateway: "100.96.0.2"}},
				DefaultFallback:   &route.PersistedRoute{CIDR: "0.0.0.0/0", Interface: "eth0", Gateway: "172.34.0.1"},
			},
			ExitServiceSnapshot: &state.PersistedExitServiceSnapshot{
				SelectedExitTunnelConfigs: []state.PersistedIPTunnelConfig{{Name: "ettnodea0"}},
				NATConfigs:                []state.PersistedNATConfig{{Enabled: true, Mode: "snat"}},
			},
			LastReceivedConfig: &model.ConfigResponse{
				Version:            7,
				OverlayWireGuard:   &model.WireGuardConfig{InterfaceName: "easytunnel0"},
				SelectedExitTunnel: &model.SelectedExitTunnel{InterfaceName: "ettnodea0"},
				HostedExitTunnels:  []model.HostedExitTunnel{{InterfaceName: "ethosted0"}},
				Routes:             []model.RouteSpec{{CIDR: "0.0.0.0/0", Via: "100.96.0.2"}},
				SelectedExitNodeID: "node-b-id",
				DNSMode:            "override",
				DNSServers:         []string{"1.1.1.1", "8.8.8.8"},
			},
		},
	}

	formatted := report.FormatText()
	checks := []string{
		"configured_node_name",
		"node-a",
		"node_id",
		"node-id-a",
		"route_snapshot",
		"present routes=1 overlay_if=easytunnel0 exit_if=ettnodea0 exit_gateway=100.96.0.2 fallback=0.0.0.0/0",
		"dns_snapshot",
		"present mode=override servers=2 [1.1.1.1,8.8.8.8]",
		"exit_service_snapshot",
		"present selected_tunnels=1 hosted_tunnels=0 forward_rules=0 nat=1 forwarding_managed=false",
		"last_config",
		"version=7 overlay_if=easytunnel0 selected_tunnel=ettnodea0 hosted_tunnels=1 [ethosted0] routes=1 selected_exit=node-b-id dns_mode=override dns_servers=2 [1.1.1.1,8.8.8.8]",
	}
	for _, check := range checks {
		if !strings.Contains(formatted, check) {
			t.Fatalf("formatted status missing %q:\n%s", check, formatted)
		}
	}
}
