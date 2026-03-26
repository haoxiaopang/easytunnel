package agent

import (
	"testing"

	"easytunnel/internal/model"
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
