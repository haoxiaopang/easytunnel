//go:build linux

package server

import (
	"context"
	"fmt"

	"easytunnel/internal/wg"
)

const (
	exitRelayPortMin = 21000
	exitRelayPortMax = 21999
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
	if err := m.ensureActiveInstances(ctx); err != nil {
		return err
	}
	if m.useSingleExitCompatibilityPath() {
		return m.syncSingleExitCompatibilityPath(ctx, overlay)
	}
	return m.syncExperimentalMultiExitPath(ctx, overlay)
}

func (m *ExitRelayPool) syncSingleExitCompatibilityPath(ctx context.Context, overlay *OverlayRelayManager) error {
	return m.syncRelayState(ctx, overlay, m.store.RelayPeers)
}

func (m *ExitRelayPool) syncExperimentalMultiExitPath(ctx context.Context, overlay *OverlayRelayManager) error {
	return m.syncRelayState(ctx, overlay, m.store.RelayPeers)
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

func (m *ExitRelayPool) ResetMode() {
	m.closeAllInstances()
	m.mode = relayModeNormal
	m.modeReason = ""
	m.instances = make(map[string]*ExitRelayInstance)
}

func (m *ExitRelayPool) instanceCount() int {
	return len(m.instances)
}

func (m *ExitRelayPool) syncInstances(plans []ExitRelayPlan) {
	if m.instances == nil {
		m.instances = make(map[string]*ExitRelayInstance)
	}
	allocatedInterfaces := make(map[string]string, len(plans))
	allocatedPorts := make(map[int]string, len(plans))
	desired := make(map[string]struct{}, len(plans))
	for _, plan := range plans {
		desired[plan.ExitNodeID] = struct{}{}
		instance, ok := m.instances[plan.ExitNodeID]
		if !ok {
			instance = &ExitRelayInstance{ExitNodeID: plan.ExitNodeID, Phase: "planned"}
			m.instances[plan.ExitNodeID] = instance
		}
		instance.ExitNodeName = plan.ExitNodeName
		instance.ExitNodeVirtualIP = plan.ExitNodeVirtualIP
		instance.ExitNodePublicKey = plan.ExitNodePublicKey
		instance.AttachedClients = cloneExitRelayClients(plan.AttachedClients)
		m.assignRuntimeResources(instance, allocatedInterfaces, allocatedPorts)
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

func (m *ExitRelayPool) ensureActiveInstances(ctx context.Context) error {
	for _, instance := range m.instances {
		if instance == nil {
			continue
		}
		if err := instance.EnsureDevice(ctx); err != nil {
			instance.Phase = "error"
			instance.LastError = err.Error()
			return fmt.Errorf("bring up exit relay instance %s: %w", instance.ExitNodeID, err)
		}
		instance.Phase = "device-ready"
		instance.LastError = ""
	}
	return nil
}

func (m *ExitRelayPool) assignRuntimeResources(instance *ExitRelayInstance, allocatedInterfaces map[string]string, allocatedPorts map[int]string) {
	if instance == nil {
		return
	}
	if instance.InterfaceName != "" {
		allocatedInterfaces[instance.InterfaceName] = instance.ExitNodeID
	} else {
		instance.InterfaceName = m.allocateInterfaceName(instance.ExitNodeID, allocatedInterfaces)
	}
	if instance.ListenPort >= exitRelayPortMin && instance.ListenPort <= exitRelayPortMax {
		allocatedPorts[instance.ListenPort] = instance.ExitNodeID
	} else {
		instance.ListenPort = m.allocateListenPort(instance.ExitNodeID, allocatedPorts)
	}
	if instance.PrivateKeyPath == "" {
		instance.PrivateKeyPath = exitRelayPrivateKeyPath(m.cfg.RelayPrivateKeyPath, instance.ExitNodeID)
	}
	if instance.AppliedPeers == nil {
		instance.AppliedPeers = nil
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

func (m *ExitRelayPool) allocateListenPort(exitNodeID string, allocated map[int]string) int {
	span := exitRelayPortMax - exitRelayPortMin + 1
	start := int(stableExitRelayHash(exitNodeID) % uint32(span))
	for offset := 0; offset < span; offset++ {
		candidate := exitRelayPortMin + ((start + offset) % span)
		owner, exists := allocated[candidate]
		if !exists || owner == exitNodeID {
			allocated[candidate] = exitNodeID
			return candidate
		}
	}
	return 0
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
		if instance.Device != nil {
			instance.Phase = "device-ready"
		} else {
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
