//go:build linux

package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"sync"

	"easytunnel/internal/config"
	"easytunnel/internal/platform"
	"easytunnel/internal/wg"

	"github.com/vishvananda/netlink"
)

type RelayManager struct {
	cfg               *config.ServerConfig
	store             *Store
	network           platform.NetworkManager
	privateKey        string
	device            *wg.Device
	appliedPeers      []wg.PeerConfig
	appliedExitRoutes []relayExitRoute
	mode              string
	modeReason        string
	forwardingManaged bool
	mu                sync.Mutex
	closed            bool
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
	ForwardingManaged bool   `json:"forwarding_managed"`
}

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
		cfg:        cfg,
		store:      store,
		network:    platform.NewNetworkManager("linux"),
		privateKey: privateKey,
		mode:       relayModeNormal,
	}, nil
}

func (m *RelayManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return fmt.Errorf("relay manager is closed")
	}
	if err := m.network.Initialize(ctx); err != nil {
		return fmt.Errorf("initialize relay network manager: %w", err)
	}
	if err := m.ensureDevice(ctx); err != nil {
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
			rollbackErr := m.rollbackStartLocked(ctx)
			if rollbackErr != nil {
				return fmt.Errorf("enable ipv4 forwarding: %w (rollback failed: %v)", err, rollbackErr)
			}
			return fmt.Errorf("enable ipv4 forwarding: %w", err)
		}
		m.forwardingManaged = true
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
	if err := m.ensureDevice(ctx); err != nil {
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
	if err := m.clearManagedExitRoutesLocked(); err != nil {
		closeErr = err
	}
	if m.forwardingManaged {
		if err := m.network.DisableForwarding(context.Background()); err != nil && closeErr == nil {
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
	m.mode = relayModeNormal
	m.modeReason = ""
	return closeErr
}

func (m *RelayManager) Status() RelayStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RelayStatus{
		Mode:              m.mode,
		Reason:            m.modeReason,
		AppliedPeerCount:  len(m.appliedPeers),
		AppliedRouteCount: len(m.appliedExitRoutes),
		ForwardingManaged: m.forwardingManaged,
	}
}

func (m *RelayManager) ensureDevice(ctx context.Context) error {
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
	if err := m.clearManagedExitRoutesLocked(); err != nil {
		firstErr = err
	}
	if m.device != nil {
		if err := m.device.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		m.device = nil
	}
	if m.forwardingManaged {
		if err := m.network.DisableForwarding(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
		m.forwardingManaged = false
	}
	return firstErr
}

func (m *RelayManager) setRelayAddress(ctx context.Context) error {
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
	if err := m.store.normalizeInvalidExitSelections(); err != nil {
		return fmt.Errorf("normalize invalid exit selections: %w", err)
	}
	peers, err := m.store.RelayPeers()
	if err != nil {
		if errors.Is(err, ErrExitNodeConflict) {
			if safeErr := m.applySafeRelayStateLocked(ctx); safeErr != nil {
				return fmt.Errorf("load relay peers: %w (safe fallback failed: %v)", err, safeErr)
			}
			m.setModeLocked(relayModeSafeBase, err.Error())
			log.Printf("relay entered safe-baseline mode: %v", err)
			return err
		}
		return fmt.Errorf("load relay peers: %w", err)
	}
	selections, err := m.store.RelayExitSelections()
	if err != nil {
		if errors.Is(err, ErrExitNodeConflict) {
			if safeErr := m.applySafeRelayStateLocked(ctx); safeErr != nil {
				return fmt.Errorf("load relay exit selections: %w (safe fallback failed: %v)", err, safeErr)
			}
			m.setModeLocked(relayModeSafeBase, err.Error())
			log.Printf("relay entered safe-baseline mode: %v", err)
			return err
		}
		return fmt.Errorf("load relay exit selections: %w", err)
	}
	wgPeers := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		wgPeers = append(wgPeers, wg.PeerConfig{
			PublicKey:           peer.WireGuardPublicKey,
			AllowedIPs:          peer.AllowedIPs,
			PersistentKeepalive: 25,
		})
	}
	desiredExitRoutes, err := buildDesiredExitRoutes(selections)
	if err != nil {
		return err
	}
	if err := m.applyDesiredStateLocked(ctx, wgPeers, desiredExitRoutes); err != nil {
		return err
	}
	if m.mode != relayModeNormal || m.modeReason != "" {
		log.Printf("relay resumed normal mode: peers=%d exit-routes=%d", len(wgPeers), len(desiredExitRoutes))
	}
	m.setModeLocked(relayModeNormal, "")
	return nil
}

func (m *RelayManager) applySafeRelayStateLocked(ctx context.Context) error {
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
	return m.applyDesiredStateLocked(ctx, wgPeers, nil)
}

func (m *RelayManager) setModeLocked(mode, reason string) {
	m.mode = mode
	m.modeReason = reason
}

func (m *RelayManager) applyDesiredStateLocked(ctx context.Context, wgPeers []wg.PeerConfig, desiredExitRoutes []relayExitRoute) error {
	previousPeers := clonePeerConfigs(m.appliedPeers)
	previousExitRoutes := cloneExitRoutes(m.appliedExitRoutes)
	if err := m.applyPeerConfigLocked(wgPeers); err != nil {
		return fmt.Errorf("apply relay peer config: %w", err)
	}
	if err := m.setRelayAddress(ctx); err != nil {
		if rollbackErr := m.applyPeerConfigLocked(previousPeers); rollbackErr != nil {
			return fmt.Errorf("set relay interface address: %w (rollback peers failed: %v)", err, rollbackErr)
		}
		m.appliedPeers = previousPeers
		return err
	}
	if err := m.replaceExitRoutesLocked(desiredExitRoutes); err != nil {
		rollbackErr := m.rollbackSyncLocked(previousPeers, previousExitRoutes)
		if rollbackErr != nil {
			return fmt.Errorf("sync relay exit routes: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("sync relay exit routes: %w", err)
	}
	m.appliedPeers = clonePeerConfigs(wgPeers)
	return nil
}

func (m *RelayManager) replaceExitRoutesLocked(desired []relayExitRoute) error {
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
		if err := m.installExitRouteLocked(route); err != nil {
			if rollbackErr := m.rollbackExitRouteDiffLocked(added, previous); rollbackErr != nil {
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
		if err := m.removeExitRouteLocked(route); err != nil {
			if rollbackErr := m.rollbackExitRouteDiffLocked(added, previous); rollbackErr != nil {
				return fmt.Errorf("remove relay exit route for %s: %w (rollback failed: %v)", route.SourceCIDR, err, rollbackErr)
			}
			return fmt.Errorf("remove relay exit route for %s: %w", route.SourceCIDR, err)
		}
	}

	m.appliedExitRoutes = cloneExitRoutes(desired)
	return nil
}

func (m *RelayManager) installExitRouteLocked(route relayExitRoute) error {
	rule, err := buildExitRule(route)
	if err != nil {
		return err
	}
	if err := netlink.RuleAdd(rule); err != nil && !isNetlinkExist(err) {
		return fmt.Errorf("add policy rule: %w", err)
	}
	link, err := netlink.LinkByName(m.cfg.RelayInterfaceName)
	if err != nil {
		return fmt.Errorf("lookup relay interface %q: %w", m.cfg.RelayInterfaceName, err)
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

func (m *RelayManager) removeExitRouteLocked(route relayExitRoute) error {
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

func (m *RelayManager) rollbackExitRouteDiffLocked(added []relayExitRoute, previous []relayExitRoute) error {
	var firstErr error
	for index := len(added) - 1; index >= 0; index-- {
		route := added[index]
		if err := m.removeExitRouteLocked(route); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("remove added relay exit route for %s: %w", route.SourceCIDR, err)
		}
	}
	for _, route := range previous {
		if err := m.installExitRouteLocked(route); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("restore relay exit route for %s: %w", route.SourceCIDR, err)
		}
	}
	if firstErr == nil {
		m.appliedExitRoutes = cloneExitRoutes(previous)
	}
	return firstErr
}

func (m *RelayManager) restoreExitRoutesLocked(routes []relayExitRoute) error {
	if err := m.clearManagedExitRoutesLocked(); err != nil {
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
		link, err := netlink.LinkByName(m.cfg.RelayInterfaceName)
		if err != nil {
			return fmt.Errorf("lookup relay interface %q during restore: %w", m.cfg.RelayInterfaceName, err)
		}
		defaultRoute := netlink.Route{Table: route.Table, LinkIndex: link.Attrs().Index, Dst: relayDefaultCIDR(), Scope: netlink.SCOPE_UNIVERSE}
		if err := netlink.RouteReplace(&defaultRoute); err != nil {
			return fmt.Errorf("restore relay default route for %s: %w", route.SourceCIDR, err)
		}
	}
	m.appliedExitRoutes = cloneExitRoutes(routes)
	return nil
}

func (m *RelayManager) clearExitRoutesLocked() error {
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

func (m *RelayManager) clearManagedExitRoutesLocked() error {
	if err := m.clearManagedRoutesByTableLocked(); err != nil {
		return err
	}
	if err := m.clearManagedRulesLocked(); err != nil {
		return err
	}
	m.appliedExitRoutes = nil
	return nil
}

func (m *RelayManager) rollbackSyncLocked(previousPeers []wg.PeerConfig, previousExitRoutes []relayExitRoute) error {
	if err := m.applyPeerConfigLocked(previousPeers); err != nil {
		return fmt.Errorf("restore relay peers: %w", err)
	}
	m.appliedPeers = clonePeerConfigs(previousPeers)
	if err := m.setRelayAddress(context.Background()); err != nil {
		return fmt.Errorf("restore relay address: %w", err)
	}
	if err := m.restoreExitRoutesLocked(previousExitRoutes); err != nil {
		return fmt.Errorf("restore relay exit routes: %w", err)
	}
	return nil
}

func (m *RelayManager) applyPeerConfigLocked(peers []wg.PeerConfig) error {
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

func relayExitRouteKey(route relayExitRoute) string {
	return fmt.Sprintf("%s|%d|%d", route.SourceCIDR, route.Table, route.Priority)
}

func (m *RelayManager) clearManagedRulesLocked() error {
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

func (m *RelayManager) clearManagedRoutesByTableLocked() error {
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
