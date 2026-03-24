//go:build linux

package platform

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
)

func TestBuildNetlinkRoutePreservesGatewayForDefaultRoute(t *testing.T) {
	_, cidr, err := net.ParseCIDR("0.0.0.0/0")
	if err != nil {
		t.Fatalf("parse default cidr: %v", err)
	}
	gateway := net.ParseIP("192.168.0.1")
	entry := buildNetlinkRoute(Route{CIDR: cidr, Interface: "eth0", Gateway: gateway, Metric: 10}, 3)
	if entry.Gw == nil || !entry.Gw.Equal(gateway) {
		t.Fatalf("default route gateway lost: got=%v want=%v", entry.Gw, gateway)
	}
	if entry.Scope == netlink.SCOPE_LINK {
		t.Fatalf("default route should not become scope link when gateway exists")
	}
}

func TestBuildNetlinkRouteDropsGatewayForOnLinkSubnetRoute(t *testing.T) {
	_, cidr, err := net.ParseCIDR("10.20.30.0/24")
	if err != nil {
		t.Fatalf("parse subnet cidr: %v", err)
	}
	gateway := net.ParseIP("10.20.30.1")
	entry := buildNetlinkRoute(Route{CIDR: cidr, Interface: "tun0", Gateway: gateway, Metric: 100}, 5)
	if entry.Gw != nil {
		t.Fatalf("on-link subnet route should not keep gateway: got=%v", entry.Gw)
	}
	if entry.Scope != netlink.SCOPE_LINK {
		t.Fatalf("on-link subnet route should use scope link: got=%v", entry.Scope)
	}
}

func TestResolveIPTablesBinaryPrefersExistingAbsoluteCandidate(t *testing.T) {
	tempDir := t.TempDir()
	fake := filepath.Join(tempDir, "iptables-nft")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake iptables binary: %v", err)
	}
	resolved, err := resolveIPTablesBinaryFromCandidates([]string{"/definitely/missing/iptables", fake})
	if err != nil {
		t.Fatalf("resolve iptables binary: %v", err)
	}
	if resolved != fake {
		t.Fatalf("resolved binary mismatch: got=%q want=%q", resolved, fake)
	}
}

func TestResolveIPTablesBinaryReturnsHelpfulErrorWhenMissing(t *testing.T) {
	_, err := resolveIPTablesBinaryFromCandidates([]string{"/definitely/missing/iptables", "/still/missing/iptables-nft"})
	if err == nil {
		t.Fatalf("expected missing iptables error")
	}
	if !strings.Contains(err.Error(), "iptables compatible binary not found") {
		t.Fatalf("unexpected missing iptables error: %v", err)
	}
}
