package route

import (
	"net"
	"testing"

	"easytunnel/internal/platform"
)

func TestPersistedSnapshotReturnsNilWhenRoutesFullyCleared(t *testing.T) {
	manager := New(platform.StubManager{}, "easytunnel0")
	manager.SetExitRoute("ettselected0", net.ParseIP("100.96.0.2"))
	manager.applied = []platform.Route{{
		CIDR:      mustParseCIDR(t, "0.0.0.0/0"),
		Interface: "ettselected0",
		Gateway:   net.ParseIP("100.96.0.2"),
	}}

	manager.applied = nil
	manager.defaultFallback = nil
	manager.exitIfName = ""
	manager.exitGateway = nil

	if snapshot := manager.PersistedSnapshot(); snapshot != nil {
		t.Fatalf("expected nil persisted snapshot after full cleanup, got %+v", snapshot)
	}
}

func mustParseCIDR(t *testing.T, value string) *net.IPNet {
	t.Helper()
	_, cidr, err := net.ParseCIDR(value)
	if err != nil {
		t.Fatalf("parse cidr %q: %v", value, err)
	}
	return cidr
}
