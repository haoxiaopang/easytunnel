//go:build linux

package server

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
	"easytunnel/internal/platform"
	"easytunnel/internal/wg"
	"easytunnel/internal/wgkey"

	"github.com/vishvananda/netlink"
)

type RelayManager struct {
	cfg      *config.ServerConfig
	store    *Store
	overlay  *OverlayRelayManager
	exitPool *ExitRelayPool
	mu       sync.Mutex
	closed   bool
}

const (
	relayExitTableMin = 20000
	relayExitTableMax = 20255
	relayModeNormal   = "normal"
	relayModeSafeBase = "safe-baseline"
)

type RelayStatus struct {
	Mode              string `json:"mode"`
	Reason            string `json:"reason,omitempty"`
	AppliedPeerCount  int    `json:"applied_peer_count"`
	AppliedRouteCount int    `json:"applied_exit_route_count"`
	ExitInstanceCount int    `json:"exit_instance_count"`
	ForwardingManaged bool   `json:"forwarding_managed"`
}

type OverlayRelayManager struct {
	cfg               *config.ServerConfig
	network           platform.NetworkManager
	privateKey        string
	device            *wg.Device
	appliedPeers      []wg.PeerConfig
	forwardingManaged bool
}

type ExitRelayPool struct {
	cfg               *config.ServerConfig
	store             *Store
	appliedExitRoutes []relayExitRoute
	instances         map[string]*ExitRelayInstance
	mode              string
	modeReason        string
}

type ExitRelayInstance struct {
	ExitNodeID        string
	ExitNodeName      string
	ExitNodeVirtualIP string
	ExitNodePublicKey string
	AttachedClients   []ExitRelayClient
	InterfaceName     string
	ListenPort        int
	PrivateKeyPath    string
	PrivateKey        string
	PublicKey         string
	Device            *wg.Device
	AppliedPeers      []wg.PeerConfig
	Phase             string
	LastError         string
}

const (
	exitRelayPortMin = 21000
	exitRelayPortMax = 21999
)

type relayExitRoute struct {
	SourceCIDR string
	Table      int
	Priority   int
}

func NewRelayManager(cfg *config.ServerConfig, store *Store, privateKey string) (*RelayManager, error) {
	if cfg == nil {
		return nil, fmt.Errorf("server config is required")
	}
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	return &RelayManager{
		cfg:   cfg,
		store: store,
		overlay: &OverlayRelayManager{
			cfg:        cfg,
			network:    platform.NewNetworkManager("linux"),
			privateKey: privateKey,
		},
		exitPool: &ExitRelayPool{
			cfg:       cfg,
			store:     store,
			instances: make(map[string]*ExitRelayInstance),
			mode:      relayModeNormal,
		},
	}, nil
}

func (m *RelayManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return fmt.Errorf("relay manager is closed")
	}
	if err := m.overlay.Start(ctx); err != nil {
		rollbackErr := m.rollbackStartLocked(ctx)
		if rollbackErr != nil {
			return fmt.Errorf("start overlay relay: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("start overlay relay: %w", err)
	}
	if err := m.syncLocked(ctx); err != nil {
		if errors.Is(err, ErrExitNodeConflict) {
			return nil
		}
		rollbackErr := m.rollbackStartLocked(ctx)
		if rollbackErr != nil {
			return fmt.Errorf("start relay sync: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("start relay sync: %w", err)
	}
	return nil
}

func (m *RelayManager) Sync(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("relay manager is closed")
	}
	if err := m.overlay.EnsureDevice(ctx); err != nil {
		return err
	}
	return m.syncLocked(ctx)
}

func (m *RelayManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	var closeErr error
	if err := m.exitPool.ClearManagedExitRoutes(); err != nil {
		closeErr = err
	}
	if err := m.overlay.Close(); err != nil && closeErr == nil {
		closeErr = err
	}
	m.exitPool.ResetMode()
	return closeErr
}

func (m *RelayManager) Status() RelayStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RelayStatus{
		Mode:              m.exitPool.mode,
		Reason:            m.exitPool.modeReason,
		AppliedPeerCount:  len(m.overlay.appliedPeers),
		AppliedRouteCount: len(m.exitPool.appliedExitRoutes),
		ExitInstanceCount: m.exitPool.instanceCount(),
		ForwardingManaged: m.overlay.forwardingManaged,
	}
}

func (m *RelayManager) EnrichConfigSnapshot(nodeID string, snapshot *model.ConfigResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if snapshot == nil {
		return nil
	}
	attachment, err := m.selectedExitAttachmentLocked(nodeID)
	if err != nil {
		return err
	}
	snapshot.SelectedExitAttachment = attachment
	hosted, err := m.hostedExitAttachmentsLocked(snapshot.Self.ID)
	if err != nil {
		return err
	}
	snapshot.HostedExitAttachments = hosted
	return nil
}

func (m *RelayManager) selectedExitAttachmentLocked(nodeID string) (*model.ExitRelayAttachment, error) {
	selectedExitNodeID, enabled, err := m.store.selectedExitNode(nodeID)
	if err != nil {
		return nil, err
	}
	if !enabled || strings.TrimSpace(selectedExitNodeID) == "" {
		return nil, nil
	}
	instance, ok := m.exitPool.instances[selectedExitNodeID]
	if !ok || instance == nil || instance.Device == nil || instance.PublicKey == "" || instance.ListenPort == 0 {
		return nil, nil
	}
	endpoint, err := replaceEndpointPort(m.cfg.RelayEndpoint, instance.ListenPort)
	if err != nil {
		return nil, err
	}
	return &model.ExitRelayAttachment{
		TunnelID:            instance.ExitNodeID,
		ExitNodeID:          instance.ExitNodeID,
		RelayEndpoint:       endpoint,
		RelayPublicKey:      instance.PublicKey,
		AllowedIPs:          []string{"0.0.0.0/1", "128.0.0.0/1"},
		PersistentKeepalive: 25,
	}, nil
}

func (m *RelayManager) hostedExitAttachmentsLocked(nodeID string) ([]model.HostedExitRelayAttachment, error) {
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil
	}
	instance, ok := m.exitPool.instances[nodeID]
	if !ok || instance == nil || instance.Device == nil || instance.PublicKey == "" || instance.ListenPort == 0 {
		return nil, nil
	}
	endpoint, err := replaceEndpointPort(m.cfg.RelayEndpoint, instance.ListenPort)
	if err != nil {
		return nil, err
	}
	allowedIPs := make([]string, 0, len(instance.AttachedClients))
	for _, client := range instance.AttachedClients {
		if strings.TrimSpace(client.VirtualIP) == "" {
			continue
		}
		allowedIPs = append(allowedIPs, client.VirtualIP+"/32")
	}
	return []model.HostedExitRelayAttachment{{
		TunnelID:            instance.ExitNodeID,
		RelayEndpoint:       endpoint,
		RelayPublicKey:      instance.PublicKey,
		AllowedIPs:          allowedIPs,
		PersistentKeepalive: 25,
	}}, nil
}

func (m *OverlayRelayManager) Start(ctx context.Context) error {
	if err := m.network.Initialize(ctx); err != nil {
		return fmt.Errorf("initialize relay network manager: %w", err)
	}
	if err := m.EnsureDevice(ctx); err != nil {
		return err
	}
	if err := m.setRelayAddress(ctx); err != nil {
		return err
	}
	forwardingEnabled, err := m.network.ForwardingEnabled(ctx)
	if err != nil {
		return fmt.Errorf("check ipv4 forwarding: %w", err)
	}
	if !forwardingEnabled {
		if err := m.network.EnableForwarding(ctx); err != nil {
			return fmt.Errorf("enable ipv4 forwarding: %w", err)
		}
		m.forwardingManaged = true
	}
	return nil
}

func (m *OverlayRelayManager) EnsureDevice(ctx context.Context) error {
	if m.device != nil {
		return nil
	}
	listenPort, err := relayListenPort(m.cfg.RelayEndpoint)
	if err != nil {
		return err
	}
	device, err := wg.New(wg.Config{
		InterfaceName: m.cfg.RelayInterfaceName,
		PrivateKey:    m.privateKey,
		ListenPort:    listenPort,
	})
	if err != nil {
		return fmt.Errorf("create relay wireguard device: %w", err)
	}
	m.device = device
	if err := m.setRelayAddress(ctx); err != nil {
		_ = device.Close()
		m.device = nil
		return err
	}
	return nil
}

func (m *RelayManager) rollbackStartLocked(ctx context.Context) error {
	var firstErr error
	if err := m.exitPool.ClearManagedExitRoutes(); err != nil {
		firstErr = err
	}
	if err := m.overlay.RollbackStart(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	m.exitPool.ResetMode()
	return firstErr
}

func (m *OverlayRelayManager) RollbackStart(ctx context.Context) error {
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if m.device != nil {
		recordErr(m.device.Close())
		m.device = nil
	}
	if m.forwardingManaged {
		recordErr(m.network.DisableForwarding(ctx))
		m.forwardingManaged = false
	}
	return firstErr
}

func (m *OverlayRelayManager) setRelayAddress(ctx context.Context) error {
	vip := net.ParseIP(m.cfg.RelayVirtualIP)
	if vip == nil {
		return fmt.Errorf("invalid relay virtual ip %q", m.cfg.RelayVirtualIP)
	}
	_, network, err := net.ParseCIDR(m.cfg.NetworkCIDR)
	if err != nil {
		return fmt.Errorf("parse network cidr: %w", err)
	}
	prefixLen, _ := network.Mask.Size()
	if err := m.network.SetInterfaceAddress(ctx, m.cfg.RelayInterfaceName, vip, prefixLen); err != nil {
		return fmt.Errorf("set relay interface address: %w", err)
	}
	return nil
}

func (m *RelayManager) syncLocked(ctx context.Context) error {
	if err := m.exitPool.Sync(ctx, m.overlay); err != nil {
		return err
	}
	if m.exitPool.mode != relayModeNormal || m.exitPool.modeReason != "" {
		log.Printf("relay resumed normal mode: peers=%d exit-routes=%d", len(m.overlay.appliedPeers), len(m.exitPool.appliedExitRoutes))
	}
	m.exitPool.setMode(relayModeNormal, "")
	return nil
}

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
	peers, err := m.store.RelayPeers()
	if err != nil {
		return fmt.Errorf("load relay peers: %w", err)
	}
	wgPeers := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		wgPeers = append(wgPeers, wg.PeerConfig{
			PublicKey:           peer.WireGuardPublicKey,
			AllowedIPs:          peer.AllowedIPs,
			PersistentKeepalive: 25,
		})
	}
	desiredExitRoutes, err := buildDesiredExitRoutes(nil)
	if err != nil {
		return err
	}
	m.markInstancesReady()
	return m.applyDesiredState(ctx, overlay, wgPeers, desiredExitRoutes)
}

func (m *ExitRelayPool) applySafeRelayState(ctx context.Context, overlay *OverlayRelayManager) error {
	peers, err := m.store.RelayBasePeers()
	if err != nil {
		return fmt.Errorf("load relay safe peers: %w", err)
	}
	wgPeers := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		wgPeers = append(wgPeers, wg.PeerConfig{
			PublicKey:           peer.WireGuardPublicKey,
			AllowedIPs:          peer.AllowedIPs,
			PersistentKeepalive: 25,
		})
	}
	m.markAllInstancesPhase("safe-baseline")
	return m.applyDesiredState(ctx, overlay, wgPeers, nil)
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

func (m *ExitRelayPool) replaceExitRoutes(overlay *OverlayRelayManager, desired []relayExitRoute) error {
	previous := cloneExitRoutes(m.appliedExitRoutes)
	previousByKey := make(map[string]relayExitRoute, len(previous))
	for _, route := range previous {
		previousByKey[relayExitRouteKey(route)] = route
	}
	desiredByKey := make(map[string]relayExitRoute, len(desired))
	for _, route := range desired {
		desiredByKey[relayExitRouteKey(route)] = route
	}

	added := make([]relayExitRoute, 0, len(desired))
	for _, route := range desired {
		if _, ok := previousByKey[relayExitRouteKey(route)]; ok {
			continue
		}
		if err := m.installExitRoute(overlay, route); err != nil {
			if rollbackErr := m.rollbackExitRouteDiff(overlay, added, previous); rollbackErr != nil {
				return fmt.Errorf("install relay exit route for %s: %w (rollback failed: %v)", route.SourceCIDR, err, rollbackErr)
			}
			return fmt.Errorf("install relay exit route for %s: %w", route.SourceCIDR, err)
		}
		added = append(added, route)
	}

	for _, route := range previous {
		if _, ok := desiredByKey[relayExitRouteKey(route)]; ok {
			continue
		}
		if err := m.removeExitRoute(route); err != nil {
			if rollbackErr := m.rollbackExitRouteDiff(overlay, added, previous); rollbackErr != nil {
				return fmt.Errorf("remove relay exit route for %s: %w (rollback failed: %v)", route.SourceCIDR, err, rollbackErr)
			}
			return fmt.Errorf("remove relay exit route for %s: %w", route.SourceCIDR, err)
		}
	}

	m.appliedExitRoutes = cloneExitRoutes(desired)
	return nil
}

func (m *ExitRelayPool) installExitRoute(overlay *OverlayRelayManager, route relayExitRoute) error {
	rule, err := buildExitRule(route)
	if err != nil {
		return err
	}
	if err := netlink.RuleAdd(rule); err != nil && !isNetlinkExist(err) {
		return fmt.Errorf("add policy rule: %w", err)
	}
	link, err := netlink.LinkByName(overlay.cfg.RelayInterfaceName)
	if err != nil {
		return fmt.Errorf("lookup relay interface %q: %w", overlay.cfg.RelayInterfaceName, err)
	}
	defaultRoute := netlink.Route{
		Table:     route.Table,
		LinkIndex: link.Attrs().Index,
		Dst:       relayDefaultCIDR(),
		Scope:     netlink.SCOPE_UNIVERSE,
	}
	if err := netlink.RouteReplace(&defaultRoute); err != nil {
		return fmt.Errorf("replace relay default route: %w", err)
	}
	return nil
}

func (m *ExitRelayPool) removeExitRoute(route relayExitRoute) error {
	rule, err := buildExitRule(route)
	if err == nil {
		if delErr := netlink.RuleDel(rule); delErr != nil && !isNetlinkMissing(delErr) {
			return fmt.Errorf("delete policy rule: %w", delErr)
		}
	}
	defaultRoute := netlink.Route{Table: route.Table, Dst: relayDefaultCIDR()}
	if delErr := netlink.RouteDel(&defaultRoute); delErr != nil && !isNetlinkMissing(delErr) {
		return fmt.Errorf("delete relay default route: %w", delErr)
	}
	return nil
}

func (m *ExitRelayPool) rollbackExitRouteDiff(overlay *OverlayRelayManager, added []relayExitRoute, previous []relayExitRoute) error {
	var firstErr error
	for index := len(added) - 1; index >= 0; index-- {
		route := added[index]
		if err := m.removeExitRoute(route); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("remove added relay exit route for %s: %w", route.SourceCIDR, err)
		}
	}
	for _, route := range previous {
		if err := m.installExitRoute(overlay, route); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("restore relay exit route for %s: %w", route.SourceCIDR, err)
		}
	}
	if firstErr == nil {
		m.appliedExitRoutes = cloneExitRoutes(previous)
	}
	return firstErr
}

func (m *ExitRelayPool) restoreExitRoutes(overlay *OverlayRelayManager, routes []relayExitRoute) error {
	if err := m.ClearManagedExitRoutes(); err != nil {
		return err
	}
	for _, route := range routes {
		rule, err := buildExitRule(route)
		if err != nil {
			return err
		}
		if err := netlink.RuleAdd(rule); err != nil && !isNetlinkExist(err) {
			return fmt.Errorf("restore policy rule for %s: %w", route.SourceCIDR, err)
		}
		link, err := netlink.LinkByName(overlay.cfg.RelayInterfaceName)
		if err != nil {
			return fmt.Errorf("lookup relay interface %q during restore: %w", overlay.cfg.RelayInterfaceName, err)
		}
		defaultRoute := netlink.Route{Table: route.Table, LinkIndex: link.Attrs().Index, Dst: relayDefaultCIDR(), Scope: netlink.SCOPE_UNIVERSE}
		if err := netlink.RouteReplace(&defaultRoute); err != nil {
			return fmt.Errorf("restore relay default route for %s: %w", route.SourceCIDR, err)
		}
	}
	m.appliedExitRoutes = cloneExitRoutes(routes)
	return nil
}

func (m *ExitRelayPool) clearExitRoutes() error {
	for _, route := range m.appliedExitRoutes {
		rule, err := buildExitRule(route)
		if err == nil {
			if delErr := netlink.RuleDel(rule); delErr != nil && !isNetlinkMissing(delErr) {
				return fmt.Errorf("delete policy rule for %s: %w", route.SourceCIDR, delErr)
			}
		}
		defaultRoute := netlink.Route{Table: route.Table, Dst: relayDefaultCIDR()}
		if delErr := netlink.RouteDel(&defaultRoute); delErr != nil && !isNetlinkMissing(delErr) {
			return fmt.Errorf("delete relay default route for %s: %w", route.SourceCIDR, delErr)
		}
	}
	m.appliedExitRoutes = nil
	return nil
}

func (m *ExitRelayPool) ClearManagedExitRoutes() error {
	if err := m.clearManagedRoutesByTable(); err != nil {
		return err
	}
	if err := m.clearManagedRules(); err != nil {
		return err
	}
	m.appliedExitRoutes = nil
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

func (m *OverlayRelayManager) applyPeerConfig(peers []wg.PeerConfig) error {
	if err := m.device.ApplyConfig(wg.Config{
		InterfaceName: m.cfg.RelayInterfaceName,
		PrivateKey:    m.privateKey,
		ListenPort:    mustRelayListenPort(m.cfg.RelayEndpoint),
		Peers:         peers,
	}); err != nil {
		return err
	}
	return nil
}

func buildDesiredExitRoutes(selections []RelayExitSelection) ([]relayExitRoute, error) {
	desired := make([]relayExitRoute, 0, len(selections))
	for _, selection := range selections {
		route, err := relayExitRouteForClient(selection.ClientVirtualIP)
		if err != nil {
			return nil, err
		}
		desired = append(desired, route)
	}
	return desired, nil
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

func (i *ExitRelayInstance) PrepareRuntime() error {
	if i == nil {
		return nil
	}
	if strings.TrimSpace(i.PrivateKeyPath) == "" {
		return fmt.Errorf("exit relay private key path is empty")
	}
	privateKey, err := wgkey.EnsurePrivateKey(i.PrivateKeyPath)
	if err != nil {
		return fmt.Errorf("ensure exit relay private key: %w", err)
	}
	publicKey, err := wgkey.PublicFromPrivate(privateKey)
	if err != nil {
		return fmt.Errorf("derive exit relay public key: %w", err)
	}
	i.PrivateKey = privateKey
	i.PublicKey = publicKey
	if i.Phase == "" || i.Phase == "planned" {
		i.Phase = "runtime-prepared"
	}
	return nil
}

func (i *ExitRelayInstance) EnsureDevice(ctx context.Context) error {
	if i == nil {
		return nil
	}
	if err := i.PrepareRuntime(); err != nil {
		return err
	}
	desiredPeers, err := i.desiredPeers()
	if err != nil {
		return err
	}
	if i.Device == nil {
		device, err := wg.New(wg.Config{
			InterfaceName: i.InterfaceName,
			PrivateKey:    i.PrivateKey,
			ListenPort:    i.ListenPort,
			Peers:         desiredPeers,
		})
		if err != nil {
			return fmt.Errorf("create exit relay device %s: %w", i.InterfaceName, err)
		}
		i.Device = device
	} else {
		if err := i.Device.ApplyConfig(wg.Config{
			InterfaceName: i.InterfaceName,
			PrivateKey:    i.PrivateKey,
			ListenPort:    i.ListenPort,
			Peers:         desiredPeers,
		}); err != nil {
			return fmt.Errorf("apply exit relay config %s: %w", i.InterfaceName, err)
		}
	}
	i.AppliedPeers = clonePeerConfigs(desiredPeers)
	i.Phase = "device-ready"
	return nil
}

func (i *ExitRelayInstance) CloseRuntime() error {
	if i == nil {
		return nil
	}
	var closeErr error
	if i.Device != nil {
		closeErr = i.Device.Close()
		i.Device = nil
	}
	i.AppliedPeers = nil
	if i.PrivateKey != "" && i.PublicKey != "" && i.Phase != "error" {
		i.Phase = "runtime-prepared"
	} else if i.Phase != "error" {
		i.Phase = "planned"
	}
	return closeErr
}

func (i *ExitRelayInstance) desiredPeers() ([]wg.PeerConfig, error) {
	if i == nil {
		return nil, nil
	}
	if strings.TrimSpace(i.ExitNodePublicKey) == "" {
		return nil, fmt.Errorf("exit node public key is empty")
	}
	peers := make([]wg.PeerConfig, 0, len(i.AttachedClients)+1)
	peers = append(peers, wg.PeerConfig{
		PublicKey:  i.ExitNodePublicKey,
		AllowedIPs: []string{"0.0.0.0/1", "128.0.0.0/1"},
	})
	for _, client := range i.AttachedClients {
		if strings.TrimSpace(client.WireGuardPublicKey) == "" {
			return nil, fmt.Errorf("client %s public key is empty", client.NodeID)
		}
		peers = append(peers, wg.PeerConfig{
			PublicKey:  client.WireGuardPublicKey,
			AllowedIPs: []string{client.VirtualIP + "/32"},
		})
	}
	return peers, nil
}

func exitRelayPrivateKeyPath(basePath, exitNodeID string) string {
	dir := filepath.Dir(basePath)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, fmt.Sprintf("easytunnel-exit-%s.key", relayInstanceIDSuffix(exitNodeID, 12)))
}

func relayInstanceInterfaceBase(exitNodeID string) string {
	return formatRelayInstanceInterfaceName("etx", relayInstanceIDSuffix(exitNodeID, 8))
}

func formatRelayInstanceInterfaceName(prefix string, suffix any) string {
	value := fmt.Sprintf("%s%s", prefix, suffix)
	if len(value) <= 15 {
		return value
	}
	return value[:15]
}

func relayInstanceIDSuffix(value string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(value))
	for _, ch := range strings.ToLower(value) {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			builder.WriteRune(ch)
		}
	}
	clean := builder.String()
	if clean == "" {
		clean = fmt.Sprintf("%x", stableExitRelayHash(value))
	}
	if len(clean) <= maxLen {
		return clean
	}
	return clean[:maxLen]
}

func stableExitRelayHash(value string) uint32 {
	hasher := fnv.New32a()
	_, _ = hasher.Write([]byte(value))
	return hasher.Sum32()
}

func relayExitRouteKey(route relayExitRoute) string {
	return fmt.Sprintf("%s|%d|%d", route.SourceCIDR, route.Table, route.Priority)
}

func (m *ExitRelayPool) clearManagedRules() error {
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("list relay policy rules: %w", err)
	}
	for _, rule := range rules {
		if rule.Table < relayExitTableMin || rule.Table > relayExitTableMax {
			continue
		}
		if rule.Src == nil || !isManagedRelaySource(rule.Src, m.cfg.NetworkCIDR) {
			continue
		}
		copyRule := rule
		if err := netlink.RuleDel(&copyRule); err != nil && !isNetlinkMissing(err) {
			return fmt.Errorf("delete managed relay rule table=%d: %w", copyRule.Table, err)
		}
	}
	return nil
}

func (m *ExitRelayPool) clearManagedRoutesByTable() error {
	for table := relayExitTableMin; table <= relayExitTableMax; table++ {
		filter := &netlink.Route{Table: table}
		routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, filter, netlink.RT_FILTER_TABLE)
		if err != nil {
			return fmt.Errorf("list relay managed routes for table %d: %w", table, err)
		}
		for _, route := range routes {
			copyRoute := route
			if err := netlink.RouteDel(&copyRoute); err != nil && !isNetlinkMissing(err) {
				return fmt.Errorf("delete managed relay route table=%d: %w", table, err)
			}
		}
	}
	return nil
}

func (m *OverlayRelayManager) Close() error {
	var closeErr error
	if m.forwardingManaged {
		if err := m.network.DisableForwarding(context.Background()); err != nil {
			closeErr = err
		}
		m.forwardingManaged = false
	}
	if m.device != nil {
		if err := m.device.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
		m.device = nil
	}
	if err := m.network.Close(); err != nil && closeErr == nil {
		closeErr = err
	}
	return closeErr
}

func relayExitRouteForClient(clientVirtualIP string) (relayExitRoute, error) {
	ip := net.ParseIP(clientVirtualIP)
	if ip == nil {
		return relayExitRoute{}, fmt.Errorf("invalid client virtual ip %q", clientVirtualIP)
	}
	ipv4 := ip.To4()
	if ipv4 == nil {
		return relayExitRoute{}, fmt.Errorf("non-ipv4 client virtual ip %q", clientVirtualIP)
	}
	return relayExitRoute{
		SourceCIDR: clientVirtualIP + "/32",
		Table:      20000 + int(ipv4[3]),
		Priority:   20000 + int(ipv4[3]),
	}, nil
}

func buildExitRule(route relayExitRoute) (*netlink.Rule, error) {
	_, src, err := net.ParseCIDR(route.SourceCIDR)
	if err != nil {
		return nil, fmt.Errorf("parse source cidr %q: %w", route.SourceCIDR, err)
	}
	rule := netlink.NewRule()
	rule.Table = route.Table
	rule.Priority = route.Priority
	rule.Src = src
	return rule, nil
}

func isNetlinkExist(err error) bool {
	return err != nil && (err.Error() == "file exists" || err.Error() == "object already exists")
}

func isNetlinkMissing(err error) bool {
	return err != nil && (err.Error() == "no such process" || err.Error() == "file does not exist")
}

func relayDefaultCIDR() *net.IPNet {
	_, cidr, _ := net.ParseCIDR("0.0.0.0/0")
	return cidr
}

func isManagedRelaySource(src *net.IPNet, networkCIDR string) bool {
	if src == nil {
		return false
	}
	_, overlayCIDR, err := net.ParseCIDR(networkCIDR)
	if err != nil || overlayCIDR == nil {
		return false
	}
	ones, bits := src.Mask.Size()
	if bits != 32 || ones != 32 {
		return false
	}
	return overlayCIDR.Contains(src.IP)
}

func relayListenPort(endpoint string) (int, error) {
	_, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return 0, fmt.Errorf("parse relay_endpoint %q: %w", endpoint, err)
	}
	listenPort, err := strconv.Atoi(port)
	if err != nil {
		return 0, fmt.Errorf("invalid relay port %q: %w", port, err)
	}
	return listenPort, nil
}

func mustRelayListenPort(endpoint string) int {
	port, err := relayListenPort(endpoint)
	if err != nil {
		return 0
	}
	return port
}

func replaceEndpointPort(endpoint string, port int) (string, error) {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse relay endpoint %q: %w", endpoint, err)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}
