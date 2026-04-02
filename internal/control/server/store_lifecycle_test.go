package server

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
)

func TestUnregisterNodeReleasesBootstrapToken(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	first, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "node-a",
		Platform:           model.PlatformLinux,
		Role:               model.RoleClient,
		WireGuardPublicKey: "pub-a",
	})
	if err != nil {
		t.Fatalf("register first node: %v", err)
	}
	removed, err := store.UnregisterNode(first.NodeID)
	if err != nil {
		t.Fatalf("unregister node: %v", err)
	}
	if !removed {
		t.Fatalf("expected node to be removed")
	}
	second, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "node-b",
		Platform:           model.PlatformLinux,
		Role:               model.RoleExitNode,
		WireGuardPublicKey: "pub-b",
		AdvertiseExitNode:  true,
	})
	if err != nil {
		t.Fatalf("register second node with reused token: %v", err)
	}
	if second.NodeID == first.NodeID {
		t.Fatalf("expected new registration to create a new node id")
	}
}

func TestPruneExpiredNodesReleasesBootstrapToken(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	registered, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "node-a",
		Platform:           model.PlatformLinux,
		Role:               model.RoleClient,
		WireGuardPublicKey: "pub-a",
	})
	if err != nil {
		t.Fatalf("register node: %v", err)
	}
	staleAt := time.Now().Add(-2 * store.cfg.HeartbeatTimeout).Unix()
	if _, err := store.db.Exec(`UPDATE nodes SET last_heartbeat_at = ? WHERE id = ?`, staleAt, registered.NodeID); err != nil {
		t.Fatalf("force node stale: %v", err)
	}
	removed, err := store.PruneExpiredNodes()
	if err != nil {
		t.Fatalf("prune expired nodes: %v", err)
	}
	if removed != 1 {
		t.Fatalf("unexpected removed node count: got=%d want=1", removed)
	}
	if _, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "node-b",
		Platform:           model.PlatformLinux,
		Role:               model.RoleClient,
		WireGuardPublicKey: "pub-b",
	}); err != nil {
		t.Fatalf("register node after prune with same token: %v", err)
	}
}

func TestConcurrentUnregisterNodeDoesNotHitSQLiteBusy(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	first, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "node-a",
		Platform:           model.PlatformLinux,
		Role:               model.RoleClient,
		WireGuardPublicKey: "pub-a",
	})
	if err != nil {
		t.Fatalf("register first node: %v", err)
	}
	second, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-b",
		NodeName:           "node-b",
		Platform:           model.PlatformLinux,
		Role:               model.RoleExitNode,
		WireGuardPublicKey: "pub-b",
		AdvertiseExitNode:  true,
	})
	if err != nil {
		t.Fatalf("register second node: %v", err)
	}

	results := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for _, nodeID := range []string{first.NodeID, second.NodeID} {
		go func(id string) {
			defer wg.Done()
			removed, err := store.UnregisterNode(id)
			if err != nil {
				results <- err
				return
			}
			if !removed {
				results <- ErrNodeAlreadyExists
				return
			}
			results <- nil
		}(nodeID)
	}
	wg.Wait()
	close(results)

	for err := range results {
		if err != nil {
			t.Fatalf("concurrent unregister failed: %v", err)
		}
	}

	var remaining int
	if err := store.db.QueryRow(`SELECT count(*) FROM nodes`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining nodes: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected all nodes removed, got=%d", remaining)
	}

	for _, token := range []string{"token-a", "token-b"} {
		var consumed int
		if err := store.db.QueryRow(`SELECT consumed FROM bootstrap_tokens WHERE token = ?`, token).Scan(&consumed); err != nil {
			t.Fatalf("query bootstrap token %s: %v", token, err)
		}
		if consumed != 0 {
			t.Fatalf("expected bootstrap token %s released, got consumed=%d", token, consumed)
		}
	}
}

func TestRegisterAndroidClientIsAllowed(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	registered, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "android-a",
		Platform:           model.PlatformAndroid,
		Role:               model.RoleClient,
		WireGuardPublicKey: "pub-android-a",
	})
	if err != nil {
		t.Fatalf("register android client: %v", err)
	}
	if registered == nil || registered.NodeID == "" {
		t.Fatalf("expected android client registration response, got %+v", registered)
	}
}

func TestRegisterAndroidExitNodeIsRejected(t *testing.T) {
	store := newTestStore(t)
	defer store.Close()

	_, err := store.RegisterNode(model.RegisterRequest{
		BootstrapToken:     "token-a",
		NodeName:           "android-exit-a",
		Platform:           model.PlatformAndroid,
		Role:               model.RoleExitNode,
		WireGuardPublicKey: "pub-android-exit-a",
		AdvertiseExitNode:  true,
	})
	if err != ErrUnsupportedPlatformRole {
		t.Fatalf("expected unsupported platform role error, got %v", err)
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(&config.ServerConfig{
		DatabasePath:       filepath.Join(t.TempDir(), "test.db"),
		NetworkCIDR:        "10.10.0.0/24",
		RelayEndpoint:      "127.0.0.1:52820",
		RelayVirtualIP:     "10.10.0.1",
		BootstrapTokens:    []string{"token-a", "token-b"},
		HeartbeatInterval:  5 * time.Second,
		HeartbeatTimeout:   12 * time.Second,
		RelayInterfaceName: "ettest0",
	})
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	return store
}
