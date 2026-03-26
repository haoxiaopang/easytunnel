//go:build linux

package server

import (
	"context"
	"fmt"
	"testing"

	"easytunnel/internal/model"
	"easytunnel/internal/wg"
)

func TestExitTunnelPoolSyncRollsBackRuntimeStateOnApplyFailure(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	clientNode, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "client-a",
		Platform:           model.PlatformLinux,
		Role:               model.RoleClient,
		WireGuardPublicKey: "pub-client-a",
	})
	if err != nil {
		t.Fatalf("register client node: %v", err)
	}
	exitNode, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-b",
		NodeName:           "exit-b",
		Platform:           model.PlatformLinux,
		Role:               model.RoleExitNode,
		WireGuardPublicKey: "pub-exit-b",
		AdvertiseExitNode:  true,
	})
	if err != nil {
		t.Fatalf("register exit node: %v", err)
	}
	if _, err := store.upsertExitSelection(clientNode.NodeID, exitNode.NodeID, true); err != nil {
		t.Fatalf("set exit selection: %v", err)
	}

	pool := &ExitTunnelPool{
		cfg:   store.cfg,
		store: store,
		runtimes: map[string]*ExitTunnelRuntime{
			"old-exit": {
				ExitNodeID:        "old-exit",
				ExitNodeVirtualIP: "10.10.0.99",
				AttachedClients: []ExitTunnelClient{{
					NodeID:             "old-client",
					NodeName:           "old-client",
					VirtualIP:          "10.10.0.98",
					WireGuardPublicKey: "old-pub",
				}},
				Phase:     "runtime-prepared",
				LastError: "",
			},
		},
		mode:       "degraded",
		modeReason: "before-sync",
	}
	overlay := &OverlayRelayManager{appliedPeers: []wg.PeerConfig{{PublicKey: "existing-peer", AllowedIPs: []string{"10.10.0.99/32"}}}}

	err = pool.syncWithPeerApply(context.Background(), overlay, func(_ context.Context, _ *OverlayRelayManager, peers []wg.PeerConfig) error {
		if len(peers) != 2 {
			t.Fatalf("unexpected peer count passed to applyFn: got=%d want=2", len(peers))
		}
		return fmt.Errorf("apply peers failed")
	})
	if err == nil {
		t.Fatalf("expected sync failure")
	}
	if got := pool.runtimeCount(); got != 1 {
		t.Fatalf("runtime count not rolled back: got=%d want=1", got)
	}
	oldRuntime, ok := pool.runtimes["old-exit"]
	if !ok {
		t.Fatalf("old runtime missing after rollback")
	}
	if oldRuntime.Phase != "runtime-prepared" {
		t.Fatalf("old runtime phase not restored: got=%q", oldRuntime.Phase)
	}
	if pool.mode != "degraded" || pool.modeReason != "before-sync" {
		t.Fatalf("relay mode not restored: got=%q/%q", pool.mode, pool.modeReason)
	}
	if len(overlay.appliedPeers) != 1 || overlay.appliedPeers[0].PublicKey != "existing-peer" {
		t.Fatalf("overlay peer snapshot unexpectedly changed on rollback")
	}
}
