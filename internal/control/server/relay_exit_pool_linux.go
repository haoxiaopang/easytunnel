//go:build linux

package server

import (
	"context"
	"easytunnel/internal/wg"
	"fmt"
)

func (m *ExitTunnelPool) Sync(ctx context.Context, overlay *OverlayRelayManager) error {
	if err := m.store.normalizeInvalidExitSelections(); err != nil {
		return fmt.Errorf("normalize invalid exit selections: %w", err)
	}
	plans, err := m.store.ExitTunnelPlans()
	if err != nil {
		return fmt.Errorf("load exit tunnel plans: %w", err)
	}
	m.syncTunnelRuntimes(plans)
	peers, err := m.store.RelayBasePeers()
	if err != nil {
		return fmt.Errorf("load relay peers: %w", err)
	}
	m.markTunnelRuntimesReady()
	return m.applyDesiredState(ctx, overlay, relayPeerConfigs(peers))
}

func relayPeerConfigs(peers []RelayPeer) []wg.PeerConfig {
	if len(peers) == 0 {
		return nil
	}
	wgPeers := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		wgPeers = append(wgPeers, wg.PeerConfig{
			PublicKey:           peer.WireGuardPublicKey,
			AllowedIPs:          peer.AllowedIPs,
			PersistentKeepalive: 25,
		})
	}
	return wgPeers
}

func (m *ExitTunnelPool) setMode(mode, reason string) {
	m.mode = mode
	m.modeReason = reason
}

func (m *ExitTunnelPool) ResetMode() {
	m.closeAllTunnelRuntimes()
	m.mode = relayModeNormal
	m.modeReason = ""
	m.runtimes = make(map[string]*ExitTunnelRuntime)
}

func (m *ExitTunnelPool) runtimeCount() int {
	return len(m.runtimes)
}

func (m *ExitTunnelPool) syncTunnelRuntimes(plans []ExitTunnelPlan) {
	if m.runtimes == nil {
		m.runtimes = make(map[string]*ExitTunnelRuntime)
	}
	desired := make(map[string]struct{}, len(plans))
	for _, plan := range plans {
		desired[plan.ExitNodeID] = struct{}{}
		runtime, ok := m.runtimes[plan.ExitNodeID]
		if !ok {
			runtime = &ExitTunnelRuntime{ExitNodeID: plan.ExitNodeID, Phase: "planned"}
			m.runtimes[plan.ExitNodeID] = runtime
		}
		runtime.ExitNodeVirtualIP = plan.ExitNodeVirtualIP
		runtime.AttachedClients = cloneExitTunnelClients(plan.AttachedClients)
		if err := runtime.PrepareRuntime(); err != nil {
			runtime.Phase = "error"
			runtime.LastError = err.Error()
			continue
		}
		if runtime.Phase == "" {
			runtime.Phase = "runtime-prepared"
		}
		if runtime.Phase != "error" {
			runtime.LastError = ""
		}
	}
	for exitNodeID := range m.runtimes {
		if _, ok := desired[exitNodeID]; ok {
			continue
		}
		_ = m.runtimes[exitNodeID].CloseRuntime()
		delete(m.runtimes, exitNodeID)
	}
}

func (m *ExitTunnelPool) allocateInterfaceName(exitNodeID string, allocated map[string]string) string {
	base := exitTunnelInterfaceBase(exitNodeID)
	for suffix := 0; suffix < 100; suffix++ {
		candidate := base
		if suffix > 0 {
			candidate = formatExitTunnelInterfaceName(base, suffix)
		}
		owner, exists := allocated[candidate]
		if !exists || owner == exitNodeID {
			allocated[candidate] = exitNodeID
			return candidate
		}
	}
	fallback := formatExitTunnelInterfaceName("etxrelay", int(stableExitTunnelHash(exitNodeID)%100))
	allocated[fallback] = exitNodeID
	return fallback
}

func (m *ExitTunnelPool) markAllTunnelRuntimesError(message string) {
	for _, runtime := range m.runtimes {
		_ = runtime.CloseRuntime()
		runtime.Phase = "error"
		runtime.LastError = message
	}
}

func (m *ExitTunnelPool) markAllTunnelRuntimesPhase(phase string) {
	for _, runtime := range m.runtimes {
		runtime.Phase = phase
		if phase != "device-ready" {
			_ = runtime.CloseRuntime()
		}
		if phase != "error" {
			runtime.LastError = ""
		}
	}
}

func (m *ExitTunnelPool) markTunnelRuntimesReady() {
	for _, runtime := range m.runtimes {
		if runtime.Phase == "error" {
			continue
		}
		if runtime.Phase == "" || runtime.Phase == "planned" {
			runtime.Phase = "runtime-prepared"
		}
		runtime.LastError = ""
	}
}

func (m *ExitTunnelPool) closeAllTunnelRuntimes() {
	for _, runtime := range m.runtimes {
		_ = runtime.CloseRuntime()
	}
}

func (m *ExitTunnelPool) applyDesiredState(ctx context.Context, overlay *OverlayRelayManager, wgPeers []wg.PeerConfig) error {
	previousPeers := clonePeerConfigs(overlay.appliedPeers)
	if err := overlay.applyPeerConfig(wgPeers); err != nil {
		return fmt.Errorf("apply relay peer config: %w", err)
	}
	if err := overlay.setRelayAddress(ctx); err != nil {
		if rollbackErr := overlay.applyPeerConfig(previousPeers); rollbackErr != nil {
			return fmt.Errorf("set relay interface address: %w (rollback peers failed: %v)", err, rollbackErr)
		}
		overlay.appliedPeers = previousPeers
		return err
	}
	overlay.appliedPeers = clonePeerConfigs(wgPeers)
	return nil
}

func (m *ExitTunnelPool) rollbackSync(overlay *OverlayRelayManager, previousPeers []wg.PeerConfig) error {
	if err := overlay.applyPeerConfig(previousPeers); err != nil {
		return fmt.Errorf("restore relay peers: %w", err)
	}
	overlay.appliedPeers = clonePeerConfigs(previousPeers)
	if err := overlay.setRelayAddress(context.Background()); err != nil {
		return fmt.Errorf("restore relay address: %w", err)
	}
	return nil
}

func clonePeerConfigs(peers []wg.PeerConfig) []wg.PeerConfig {
	if len(peers) == 0 {
		return nil
	}
	cloned := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		copyPeer := wg.PeerConfig{
			PublicKey:           peer.PublicKey,
			Endpoint:            peer.Endpoint,
			PersistentKeepalive: peer.PersistentKeepalive,
		}
		if len(peer.AllowedIPs) > 0 {
			copyPeer.AllowedIPs = append([]string(nil), peer.AllowedIPs...)
		}
		cloned = append(cloned, copyPeer)
	}
	return cloned
}

func cloneExitTunnelClients(clients []ExitTunnelClient) []ExitTunnelClient {
	if len(clients) == 0 {
		return nil
	}
	cloned := make([]ExitTunnelClient, len(clients))
	copy(cloned, clients)
	return cloned
}
