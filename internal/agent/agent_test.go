package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"easytunnel/internal/config"
	controlclient "easytunnel/internal/control/client"
	"easytunnel/internal/model"
	"easytunnel/internal/platform"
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

func TestRunnerDownClearsRegistrationAndRuntimeStateOnSuccessfulUnregister(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Fatalf("unexpected method: %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	fakeNetwork := &fakeNetworkManager{}
	statePath := filepath.Join(t.TempDir(), "state.json")
	store := state.New(statePath)
	localState := &state.LocalState{
		NodeID:             "node-id-a",
		AuthToken:          "token-a",
		VirtualIP:          "10.10.0.11",
		RegisteredNodeName: "node-a",
		RegisteredRole:     "client",
		RegisteredPlatform: "linux",
		LastReceivedConfig: &model.ConfigResponse{
			Version:          7,
			OverlayWireGuard: &model.WireGuardConfig{InterfaceName: "easytunnel0"},
		},
		DNSSnapshot: &state.PersistedDNSConfig{Mode: "override", Servers: []string{"1.1.1.1"}},
		RouteSnapshot: &route.PersistedSnapshot{
			InterfaceName:     "easytunnel0",
			ExitInterfaceName: "ett0",
			ExitGateway:       "100.96.0.2",
			AppliedRoutes:     []route.PersistedRoute{{CIDR: "0.0.0.0/0", Interface: "ett0", Gateway: "100.96.0.2"}},
		},
		ExitServiceSnapshot: &state.PersistedExitServiceSnapshot{
			SelectedExitTunnelConfigs: []state.PersistedIPTunnelConfig{{Name: "ett0", Local: "10.10.0.11", Remote: "10.10.0.10", AddressCIDR: "100.96.0.1/30"}},
		},
	}
	if err := store.Save(localState); err != nil {
		t.Fatalf("save initial state: %v", err)
	}

	runner := &Runner{
		cfg:     &config.ClientConfig{ControlURL: server.URL, Platform: "linux", StatePath: statePath},
		store:   store,
		client:  controlclient.New(server.URL),
		network: fakeNetwork,
		routes:  route.New(fakeNetwork, defaultInterfaceName),
		state:   StateIdle,
	}

	if err := runner.Down(context.Background()); err != nil {
		t.Fatalf("runner down: %v", err)
	}

	saved, err := store.Load()
	if err != nil {
		t.Fatalf("load saved state: %v", err)
	}
	if saved.NodeID != "" || saved.AuthToken != "" || saved.VirtualIP != "" {
		t.Fatalf("expected registration state cleared, got %+v", saved)
	}
	if saved.LastReceivedConfig != nil || saved.RouteSnapshot != nil || saved.DNSSnapshot != nil || saved.ExitServiceSnapshot != nil {
		t.Fatalf("expected runtime snapshots cleared, got %+v", saved)
	}
	if !fakeNetwork.restoreDNSCalled {
		t.Fatalf("expected RestoreDNS to be called")
	}
	if len(fakeNetwork.removedInterfaces) == 0 || fakeNetwork.removedInterfaces[0] != "easytunnel0" {
		t.Fatalf("expected overlay interface removal, got %+v", fakeNetwork.removedInterfaces)
	}
	if len(fakeNetwork.removedTunnels) != 1 || fakeNetwork.removedTunnels[0] != "ett0" {
		t.Fatalf("expected selected tunnel removal, got %+v", fakeNetwork.removedTunnels)
	}
}

func TestRunnerDownPreservesRegistrationWhenUnregisterFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer server.Close()

	fakeNetwork := &fakeNetworkManager{}
	statePath := filepath.Join(t.TempDir(), "state.json")
	store := state.New(statePath)
	localState := &state.LocalState{
		NodeID:        "node-id-a",
		AuthToken:     "token-a",
		VirtualIP:     "10.10.0.11",
		RouteSnapshot: &route.PersistedSnapshot{InterfaceName: "easytunnel0", AppliedRoutes: []route.PersistedRoute{{CIDR: "10.10.0.0/24", Interface: "easytunnel0"}}},
	}
	if err := store.Save(localState); err != nil {
		t.Fatalf("save initial state: %v", err)
	}

	runner := &Runner{
		cfg:     &config.ClientConfig{ControlURL: server.URL, Platform: "linux", StatePath: statePath},
		store:   store,
		client:  controlclient.New(server.URL),
		network: fakeNetwork,
		routes:  route.New(fakeNetwork, defaultInterfaceName),
		state:   StateIdle,
	}

	err := runner.Down(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unregister node") {
		t.Fatalf("expected unregister error, got %v", err)
	}

	saved, loadErr := store.Load()
	if loadErr != nil {
		t.Fatalf("load saved state: %v", loadErr)
	}
	if saved.NodeID != "node-id-a" || saved.AuthToken != "token-a" {
		t.Fatalf("expected registration state preserved, got %+v", saved)
	}
	if saved.RouteSnapshot != nil || saved.DNSSnapshot != nil || saved.ExitServiceSnapshot != nil {
		t.Fatalf("expected runtime snapshots cleared after cleanup, got %+v", saved)
	}
}

type fakeNetworkManager struct {
	removedInterfaces []string
	removedTunnels    []string
	restoreDNSCalled  bool
}

func (f *fakeNetworkManager) Initialize(context.Context) error { return nil }
func (f *fakeNetworkManager) CreateTUN(context.Context, platform.TUNConfig) error {
	return nil
}
func (f *fakeNetworkManager) RemoveInterface(_ context.Context, name string) error {
	f.removedInterfaces = append(f.removedInterfaces, name)
	return nil
}
func (f *fakeNetworkManager) SetInterfaceAddress(context.Context, string, net.IP, int) error {
	return nil
}
func (f *fakeNetworkManager) InstallRoute(context.Context, platform.Route) error { return nil }
func (f *fakeNetworkManager) RemoveRoute(context.Context, platform.Route) error  { return nil }
func (f *fakeNetworkManager) LookupRoute(context.Context, net.IP) (*platform.RouteInfo, error) {
	return nil, fmt.Errorf("not implemented")
}
func (f *fakeNetworkManager) ApplyDNS(context.Context, platform.DNSConfig) error { return nil }
func (f *fakeNetworkManager) RestoreDNS(context.Context) error {
	f.restoreDNSCalled = true
	return nil
}
func (f *fakeNetworkManager) ForwardingEnabled(context.Context) (bool, error) { return false, nil }
func (f *fakeNetworkManager) EnableForwarding(context.Context) error          { return nil }
func (f *fakeNetworkManager) DisableForwarding(context.Context) error         { return nil }
func (f *fakeNetworkManager) ApplyForwardRules(context.Context, platform.ForwardRuleConfig) error {
	return nil
}
func (f *fakeNetworkManager) RemoveForwardRules(context.Context, platform.ForwardRuleConfig) error {
	return nil
}
func (f *fakeNetworkManager) ApplyNAT(context.Context, platform.NATConfig) error  { return nil }
func (f *fakeNetworkManager) RemoveNAT(context.Context, platform.NATConfig) error { return nil }
func (f *fakeNetworkManager) EnsureIPTunnel(context.Context, platform.IPTunnelConfig) error {
	return nil
}
func (f *fakeNetworkManager) RemoveIPTunnel(_ context.Context, name string) error {
	f.removedTunnels = append(f.removedTunnels, name)
	return nil
}
func (f *fakeNetworkManager) Close() error { return nil }
