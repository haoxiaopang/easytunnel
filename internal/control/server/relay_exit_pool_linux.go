//go:build linux

package server

import (
	"context"
	"easytunnel/internal/wg"
	"fmt"
)

func (m *ExitRelayPool) Sync(ctx context.Context, overlay *OverlayRelayManager) error {
	if err := m.store.normalizeInvalidExitSelections(); err != nil {
		return fmt.Errorf("normalize invalid exit selections: %w", err)
	}
	plans, err := m.store.ExitRelayPlans()
	if err != nil {
		return fmt.Errorf("load exit relay plans: %w", err)
	}
	m.syncInstances(plans)
	peers, err := m.store.RelayBasePeers()
	if err != nil {
		return fmt.Errorf("load relay peers: %w", err)
	}
	m.markInstancesReady()
	return m.applyDesiredState(ctx, overlay, relayPeerConfigs(peers), nil)
}

func (m *ExitRelayPool) syncSingleExitCompatibilityPath(ctx context.Context, overlay *OverlayRelayManager) error {
	return m.syncRelayState(ctx, overlay, m.store.RelayPeers)
}

func (m *ExitRelayPool) syncExperimentalMultiExitPath(ctx context.Context, overlay *OverlayRelayManager) error {
	m.closeAllInstances()
	peers, err := m.store.RelayBasePeers()
	if err != nil {
		return fmt.Errorf("load relay peers: %w", err)
	}
	m.markInstancesReady()
	return m.applyDesiredState(ctx, overlay, relayPeerConfigs(peers), nil)
}

func (m *ExitRelayPool) syncRelayState(ctx context.Context, overlay *OverlayRelayManager, loadPeers func() ([]RelayPeer, error)) error {
	peers, err := loadPeers()
	if err != nil {
		return fmt.Errorf("load relay peers: %w", err)
	}
	selections, err := m.store.RelayExitSelections()
	if err != nil {
		return fmt.Errorf("load relay exit selections: %w", err)
	}
	desiredExitRoutes, err := m.buildDesiredExitRoutes(selections)
	if err != nil {
		return err
	}
	m.markInstancesReady()
	return m.applyDesiredState(ctx, overlay, relayPeerConfigs(peers), desiredExitRoutes)
}

func (m *ExitRelayPool) useSingleExitCompatibilityPath() bool {
	return m.instanceCount() <= 1
}

func (m *ExitRelayPool) useExperimentalMultiExitPath() bool {
	return !m.useSingleExitCompatibilityPath()
}

func (m *ExitRelayPool) applySafeRelayState(ctx context.Context, overlay *OverlayRelayManager) error {
	peers, err := m.store.RelayBasePeers()
	if err != nil {
		return fmt.Errorf("load relay safe peers: %w", err)
	}
	m.markAllInstancesPhase("safe-baseline")
	return m.applyDesiredState(ctx, overlay, relayPeerConfigs(peers), nil)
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

func (m *ExitRelayPool) setMode(mode, reason string) {
	m.mode = mode
	m.modeReason = reason
}

func (m *ExitRelayPool) appliedRouteCount() int {
	return len(m.appliedExitRoutes)
}

func (m *ExitRelayPool) ResetMode() {
	m.closeAllInstances()
	m.mode = relayModeNormal
	m.modeReason = ""
	m.appliedExitRoutes = nil
	m.instances = make(map[string]*ExitRelayInstance)
}

func (m *ExitRelayPool) instanceCount() int {
	return len(m.instances)
}

func (m *ExitRelayPool) syncInstances(plans []ExitRelayPlan) {
	if m.instances == nil {
		m.instances = make(map[string]*ExitRelayInstance)
	}
	desired := make(map[string]struct{}, len(plans))
	for _, plan := range plans {
		desired[plan.ExitNodeID] = struct{}{}
		instance, ok := m.instances[plan.ExitNodeID]
		if !ok {
			instance = &ExitRelayInstance{ExitNodeID: plan.ExitNodeID, Phase: "planned"}
			m.instances[plan.ExitNodeID] = instance
		}
		instance.ExitNodeVirtualIP = plan.ExitNodeVirtualIP
		instance.AttachedClients = cloneExitRelayClients(plan.AttachedClients)
		if err := instance.PrepareRuntime(); err != nil {
			instance.Phase = "error"
			instance.LastError = err.Error()
			continue
		}
		if instance.Phase == "" {
			instance.Phase = "runtime-prepared"
		}
		if instance.Phase != "error" {
			instance.LastError = ""
		}
	}
	for exitNodeID := range m.instances {
		if _, ok := desired[exitNodeID]; ok {
			continue
		}
		_ = m.instances[exitNodeID].CloseRuntime()
		delete(m.instances, exitNodeID)
	}
}

func (m *ExitRelayPool) allocateInterfaceName(exitNodeID string, allocated map[string]string) string {
	base := relayInstanceInterfaceBase(exitNodeID)
	for suffix := 0; suffix < 100; suffix++ {
		candidate := base
		if suffix > 0 {
			candidate = formatRelayInstanceInterfaceName(base, suffix)
		}
		owner, exists := allocated[candidate]
		if !exists || owner == exitNodeID {
			allocated[candidate] = exitNodeID
			return candidate
		}
	}
	fallback := formatRelayInstanceInterfaceName("etxrelay", int(stableExitRelayHash(exitNodeID)%100))
	allocated[fallback] = exitNodeID
	return fallback
}

func (m *ExitRelayPool) markAllInstancesError(message string) {
	for _, instance := range m.instances {
		_ = instance.CloseRuntime()
		instance.Phase = "error"
		instance.LastError = message
	}
}

func (m *ExitRelayPool) markAllInstancesPhase(phase string) {
	for _, instance := range m.instances {
		instance.Phase = phase
		if phase != "device-ready" {
			_ = instance.CloseRuntime()
		}
		if phase != "error" {
			instance.LastError = ""
		}
	}
}

func (m *ExitRelayPool) markInstancesReady() {
	for _, instance := range m.instances {
		if instance.Phase == "error" {
			continue
		}
		if instance.Phase == "" || instance.Phase == "planned" {
			instance.Phase = "runtime-prepared"
		}
		instance.LastError = ""
	}
}

func (m *ExitRelayPool) closeAllInstances() {
	for _, instance := range m.instances {
		_ = instance.CloseRuntime()
	}
}

func (m *ExitRelayPool) applyDesiredState(ctx context.Context, overlay *OverlayRelayManager, wgPeers []wg.PeerConfig, desiredExitRoutes []relayExitRoute) error {
	previousPeers := clonePeerConfigs(overlay.appliedPeers)
	previousExitRoutes := cloneExitRoutes(m.appliedExitRoutes)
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
	if err := m.replaceExitRoutes(overlay, desiredExitRoutes); err != nil {
		rollbackErr := m.rollbackSync(overlay, previousPeers, previousExitRoutes)
		if rollbackErr != nil {
			return fmt.Errorf("sync relay exit routes: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("sync relay exit routes: %w", err)
	}
	overlay.appliedPeers = clonePeerConfigs(wgPeers)
	return nil
}

func (m *ExitRelayPool) rollbackSync(overlay *OverlayRelayManager, previousPeers []wg.PeerConfig, previousExitRoutes []relayExitRoute) error {
	if err := overlay.applyPeerConfig(previousPeers); err != nil {
		return fmt.Errorf("restore relay peers: %w", err)
	}
	overlay.appliedPeers = clonePeerConfigs(previousPeers)
	if err := overlay.setRelayAddress(context.Background()); err != nil {
		return fmt.Errorf("restore relay address: %w", err)
	}
	if err := m.ClearManagedExitRoutes(); err != nil {
		return fmt.Errorf("clear relay routes before restore: %w", err)
	}
	if err := m.restoreExitRoutes(overlay, previousExitRoutes); err != nil {
		return fmt.Errorf("restore relay exit routes: %w", err)
	}
	return nil
}

func cloneExitRoutes(routes []relayExitRoute) []relayExitRoute {
	if len(routes) == 0 {
		return nil
	}
	cloned := make([]relayExitRoute, len(routes))
	copy(cloned, routes)
	return cloned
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

func cloneExitRelayClients(clients []ExitRelayClient) []ExitRelayClient {
	if len(clients) == 0 {
		return nil
	}
	cloned := make([]ExitRelayClient, len(clients))
	copy(cloned, clients)
	return cloned
}
