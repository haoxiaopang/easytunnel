package route

import (
	"context"
	"fmt"
	"net"
	"sort"

	"easytunnel/internal/model"
	"easytunnel/internal/platform"
)

type Manager struct {
	network         platform.NetworkManager
	ifName          string
	applied         []platform.Route
	defaultFallback *platform.Route
	recovery        *Snapshot
}

type Snapshot struct {
	InterfaceName   string
	AppliedRoutes   []platform.Route
	DefaultFallback *platform.Route
}

type PersistedRoute struct {
	CIDR      string `json:"cidr"`
	Interface string `json:"interface,omitempty"`
	Gateway   string `json:"gateway,omitempty"`
	Metric    int    `json:"metric,omitempty"`
}

type PersistedSnapshot struct {
	InterfaceName   string           `json:"interface_name,omitempty"`
	AppliedRoutes   []PersistedRoute `json:"applied_routes,omitempty"`
	DefaultFallback *PersistedRoute  `json:"default_fallback,omitempty"`
}

func New(network platform.NetworkManager, ifName string) *Manager {
	return &Manager{network: network, ifName: ifName}
}

func (m *Manager) SetInterfaceName(ifName string) {
	if ifName == "" {
		return
	}
	m.ifName = ifName
}

func (m *Manager) Snapshot() Snapshot {
	return Snapshot{
		InterfaceName:   m.ifName,
		AppliedRoutes:   cloneRoutes(m.applied),
		DefaultFallback: cloneRoutePtr(m.defaultFallback),
	}
}

func (m *Manager) PersistedSnapshot() *PersistedSnapshot {
	snapshot := m.Snapshot()
	if snapshot.InterfaceName == "" && len(snapshot.AppliedRoutes) == 0 && snapshot.DefaultFallback == nil {
		return nil
	}
	persisted := &PersistedSnapshot{InterfaceName: snapshot.InterfaceName}
	if len(snapshot.AppliedRoutes) > 0 {
		persisted.AppliedRoutes = make([]PersistedRoute, 0, len(snapshot.AppliedRoutes))
		for _, route := range snapshot.AppliedRoutes {
			persistedRoute, err := persistRoute(route)
			if err != nil {
				continue
			}
			persisted.AppliedRoutes = append(persisted.AppliedRoutes, persistedRoute)
		}
	}
	if snapshot.DefaultFallback != nil {
		persistedRoute, err := persistRoute(*snapshot.DefaultFallback)
		if err == nil {
			persisted.DefaultFallback = &persistedRoute
		}
	}
	if persisted.InterfaceName == "" && len(persisted.AppliedRoutes) == 0 && persisted.DefaultFallback == nil {
		return nil
	}
	return persisted
}

func (m *Manager) PrepareRecovery(snapshot *PersistedSnapshot) error {
	if snapshot == nil {
		m.recovery = nil
		return nil
	}
	recovery := &Snapshot{InterfaceName: snapshot.InterfaceName}
	if len(snapshot.AppliedRoutes) > 0 {
		recovery.AppliedRoutes = make([]platform.Route, 0, len(snapshot.AppliedRoutes))
		for _, route := range snapshot.AppliedRoutes {
			converted, err := restorePersistedRoute(route)
			if err != nil {
				return err
			}
			recovery.AppliedRoutes = append(recovery.AppliedRoutes, converted)
		}
	}
	if snapshot.DefaultFallback != nil {
		converted, err := restorePersistedRoute(*snapshot.DefaultFallback)
		if err != nil {
			return err
		}
		recovery.DefaultFallback = &converted
	}
	if recovery.InterfaceName != "" {
		m.ifName = recovery.InterfaceName
	}
	if m.defaultFallback == nil {
		m.defaultFallback = cloneRoutePtr(recovery.DefaultFallback)
	}
	m.recovery = recovery
	return nil
}

func (m *Manager) Restore(ctx context.Context, snapshot Snapshot) error {
	currentRecovery := cloneSnapshotPtr(m.recovery)
	currentApplied := cloneRoutes(m.applied)
	if len(currentApplied) == 0 && m.recovery != nil {
		currentApplied = cloneRoutes(m.recovery.AppliedRoutes)
	}
	currentHadRelayDefault := hasDefaultRouteOnInterface(currentApplied, m.ifName)
	targetHadRelayDefault := hasDefaultRouteOnInterface(snapshot.AppliedRoutes, snapshot.InterfaceName)
	rollbackFallback := cloneRoutePtr(m.defaultFallback)

	targetSet := make(map[string]struct{}, len(snapshot.AppliedRoutes))
	for _, route := range snapshot.AppliedRoutes {
		targetSet[routeKey(route)] = struct{}{}
	}
	currentSet := make(map[string]struct{}, len(currentApplied))
	for _, route := range currentApplied {
		currentSet[routeKey(route)] = struct{}{}
	}

	toInstall := make([]platform.Route, 0, len(snapshot.AppliedRoutes))
	for _, route := range snapshot.AppliedRoutes {
		if _, ok := currentSet[routeKey(route)]; ok {
			continue
		}
		toInstall = append(toInstall, route)
	}
	sort.SliceStable(toInstall, func(i, j int) bool {
		return routeOrder(toInstall[i]) < routeOrder(toInstall[j])
	})

	toRemove := make([]platform.Route, 0, len(currentApplied))
	for index := len(currentApplied) - 1; index >= 0; index-- {
		route := currentApplied[index]
		if _, ok := targetSet[routeKey(route)]; ok {
			continue
		}
		toRemove = append(toRemove, route)
	}

	installed := make([]platform.Route, 0, len(toInstall))
	for _, route := range toInstall {
		if err := m.network.InstallRoute(ctx, route); err != nil {
			if rollbackErr := m.rollbackRouteChanges(ctx, installed, nil, m.Snapshot(), currentRecovery, currentHadRelayDefault, rollbackFallback); rollbackErr != nil {
				return fmt.Errorf("restore route %s: %w (rollback failed: %v)", route.CIDR.String(), err, rollbackErr)
			}
			return fmt.Errorf("restore route %s: %w", route.CIDR.String(), err)
		}
		installed = append(installed, route)
	}

	removed := make([]platform.Route, 0, len(toRemove))
	for _, route := range toRemove {
		if err := m.network.RemoveRoute(ctx, route); err != nil {
			if rollbackErr := m.rollbackRouteChanges(ctx, installed, removed, m.Snapshot(), currentRecovery, currentHadRelayDefault, rollbackFallback); rollbackErr != nil {
				return fmt.Errorf("remove current route %s: %w (rollback failed: %v)", route.CIDR.String(), err, rollbackErr)
			}
			return fmt.Errorf("remove current route %s: %w", route.CIDR.String(), err)
		}
		removed = append(removed, route)
	}

	if currentHadRelayDefault && !targetHadRelayDefault && rollbackFallback != nil {
		if err := m.network.InstallRoute(ctx, *rollbackFallback); err != nil {
			if rollbackErr := m.rollbackRouteChanges(ctx, installed, removed, m.Snapshot(), currentRecovery, currentHadRelayDefault, rollbackFallback); rollbackErr != nil {
				return fmt.Errorf("restore fallback default route %s: %w (rollback failed: %v)", rollbackFallback.CIDR.String(), err, rollbackErr)
			}
			return fmt.Errorf("restore fallback default route %s: %w", rollbackFallback.CIDR.String(), err)
		}
	}

	m.ifName = snapshot.InterfaceName
	m.applied = cloneRoutes(snapshot.AppliedRoutes)
	m.defaultFallback = cloneRoutePtr(snapshot.DefaultFallback)
	m.recovery = nil
	return nil
}

func (m *Manager) Apply(ctx context.Context, routes []model.RouteSpec) error {
	previousSnapshot := m.Snapshot()
	previousRecovery := cloneSnapshotPtr(m.recovery)
	baselineApplied := cloneRoutes(m.applied)
	previousHadRelayDefault := hasDefaultRouteOnInterface(baselineApplied, previousSnapshot.InterfaceName)
	if len(baselineApplied) == 0 && m.recovery != nil {
		baselineApplied = cloneRoutes(m.recovery.AppliedRoutes)
		if m.defaultFallback == nil {
			m.defaultFallback = cloneRoutePtr(m.recovery.DefaultFallback)
		}
		if m.ifName == "" {
			m.ifName = m.recovery.InterfaceName
		}
		previousHadRelayDefault = hasDefaultRouteOnInterface(baselineApplied, m.ifName)
	}
	hasRelayDefault := false
	desired := make([]platform.Route, 0, len(routes))
	for _, routeSpec := range routes {
		route, err := m.toRoute(ctx, routeSpec)
		if err != nil {
			return err
		}
		if isDefaultRoute(route) && route.Interface == m.ifName {
			hasRelayDefault = true
		}
		desired = append(desired, route)
	}

	if hasRelayDefault && m.defaultFallback == nil {
		fallback, err := m.currentDefaultRoute(ctx)
		if err != nil {
			return err
		}
		if fallback != nil && fallback.Interface != m.ifName {
			m.defaultFallback = fallback
		}
	}

	sort.SliceStable(desired, func(i, j int) bool {
		return routeOrder(desired[i]) < routeOrder(desired[j])
	})

	desiredSet := make(map[string]struct{}, len(desired))
	for _, route := range desired {
		desiredSet[routeKey(route)] = struct{}{}
	}
	appliedSet := make(map[string]struct{}, len(baselineApplied))
	for _, route := range baselineApplied {
		appliedSet[routeKey(route)] = struct{}{}
	}
	rollbackFallback := cloneRoutePtr(m.defaultFallback)

	toInstall := make([]platform.Route, 0, len(desired))
	for _, route := range desired {
		if _, ok := appliedSet[routeKey(route)]; ok {
			continue
		}
		toInstall = append(toInstall, route)
	}

	toRemove := make([]platform.Route, 0, len(baselineApplied))
	for index := len(baselineApplied) - 1; index >= 0; index-- {
		route := baselineApplied[index]
		if _, ok := desiredSet[routeKey(route)]; ok {
			continue
		}
		toRemove = append(toRemove, route)
	}

	installed := make([]platform.Route, 0, len(toInstall))
	for _, route := range toInstall {
		if err := m.network.InstallRoute(ctx, route); err != nil {
			if rollbackErr := m.rollbackRouteChanges(ctx, installed, nil, previousSnapshot, previousRecovery, previousHadRelayDefault, rollbackFallback); rollbackErr != nil {
				return fmt.Errorf("install route %s: %w (rollback failed: %v)", route.CIDR.String(), err, rollbackErr)
			}
			return fmt.Errorf("install route %s: %w", route.CIDR.String(), err)
		}
		installed = append(installed, route)
	}

	removed := make([]platform.Route, 0, len(toRemove))
	for _, route := range toRemove {
		if err := m.network.RemoveRoute(ctx, route); err != nil {
			if rollbackErr := m.rollbackRouteChanges(ctx, installed, removed, previousSnapshot, previousRecovery, previousHadRelayDefault, rollbackFallback); rollbackErr != nil {
				return fmt.Errorf("remove route %s: %w (rollback failed: %v)", route.CIDR.String(), err, rollbackErr)
			}
			return fmt.Errorf("remove route %s: %w", route.CIDR.String(), err)
		}
		removed = append(removed, route)
	}

	if !hasRelayDefault && m.defaultFallback != nil {
		if err := m.network.InstallRoute(ctx, *m.defaultFallback); err != nil {
			if rollbackErr := m.rollbackRouteChanges(ctx, installed, removed, previousSnapshot, previousRecovery, previousHadRelayDefault, rollbackFallback); rollbackErr != nil {
				return fmt.Errorf("restore default route %s: %w (rollback failed: %v)", m.defaultFallback.CIDR.String(), err, rollbackErr)
			}
			return fmt.Errorf("restore default route %s: %w", m.defaultFallback.CIDR.String(), err)
		}
		m.defaultFallback = nil
	}
	m.applied = append(m.applied[:0], desired...)
	m.recovery = nil
	return nil
}

func (m *Manager) rollbackRouteChanges(ctx context.Context, installed []platform.Route, removed []platform.Route, previous Snapshot, previousRecovery *Snapshot, previousHadRelayDefault bool, rollbackFallback *platform.Route) error {
	var firstErr error
	for index := len(removed) - 1; index >= 0; index-- {
		route := removed[index]
		if err := m.network.InstallRoute(ctx, route); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("restore route %s: %w", route.CIDR.String(), err)
		}
	}
	for index := len(installed) - 1; index >= 0; index-- {
		route := installed[index]
		if err := m.network.RemoveRoute(ctx, route); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("remove installed route %s: %w", route.CIDR.String(), err)
		}
	}
	if !previousHadRelayDefault && rollbackFallback != nil {
		if err := m.network.InstallRoute(ctx, *rollbackFallback); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("restore rollback fallback route %s: %w", rollbackFallback.CIDR.String(), err)
		}
	}
	m.ifName = previous.InterfaceName
	m.applied = cloneRoutes(previous.AppliedRoutes)
	m.defaultFallback = cloneRoutePtr(previous.DefaultFallback)
	m.recovery = cloneSnapshotPtr(previousRecovery)
	return firstErr
}

func hasDefaultRouteOnInterface(routes []platform.Route, ifName string) bool {
	for _, route := range routes {
		if route.Interface == ifName && isDefaultRoute(route) {
			return true
		}
	}
	return false
}

func cloneSnapshotPtr(snapshot *Snapshot) *Snapshot {
	if snapshot == nil {
		return nil
	}
	return &Snapshot{
		InterfaceName:   snapshot.InterfaceName,
		AppliedRoutes:   cloneRoutes(snapshot.AppliedRoutes),
		DefaultFallback: cloneRoutePtr(snapshot.DefaultFallback),
	}
}

func persistRoute(route platform.Route) (PersistedRoute, error) {
	if route.CIDR == nil {
		return PersistedRoute{}, fmt.Errorf("route cidr is required")
	}
	persisted := PersistedRoute{
		CIDR:      route.CIDR.String(),
		Interface: route.Interface,
		Metric:    route.Metric,
	}
	if route.Gateway != nil {
		persisted.Gateway = route.Gateway.String()
	}
	return persisted, nil
}

func restorePersistedRoute(route PersistedRoute) (platform.Route, error) {
	_, cidr, err := net.ParseCIDR(route.CIDR)
	if err != nil {
		return platform.Route{}, fmt.Errorf("parse persisted route cidr %q: %w", route.CIDR, err)
	}
	restored := platform.Route{CIDR: cidr, Interface: route.Interface, Metric: route.Metric}
	if route.Gateway != "" {
		gateway := net.ParseIP(route.Gateway)
		if gateway == nil {
			return platform.Route{}, fmt.Errorf("parse persisted route gateway %q", route.Gateway)
		}
		restored.Gateway = gateway
	}
	return restored, nil
}

func cloneRoutes(routes []platform.Route) []platform.Route {
	if len(routes) == 0 {
		return nil
	}
	cloned := make([]platform.Route, 0, len(routes))
	for _, route := range routes {
		cloned = append(cloned, cloneRoute(route))
	}
	return cloned
}

func cloneRoute(route platform.Route) platform.Route {
	cloned := platform.Route{Interface: route.Interface, Metric: route.Metric}
	if route.CIDR != nil {
		cidrCopy := *route.CIDR
		cidrCopy.IP = append(net.IP(nil), route.CIDR.IP...)
		cloned.CIDR = &cidrCopy
	}
	if route.Gateway != nil {
		cloned.Gateway = append(net.IP(nil), route.Gateway...)
	}
	return cloned
}

func cloneRoutePtr(route *platform.Route) *platform.Route {
	if route == nil {
		return nil
	}
	cloned := cloneRoute(*route)
	return &cloned
}

func (m *Manager) toRoute(ctx context.Context, routeSpec model.RouteSpec) (platform.Route, error) {
	_, cidr, err := net.ParseCIDR(routeSpec.CIDR)
	if err != nil {
		return platform.Route{}, fmt.Errorf("parse cidr %q: %w", routeSpec.CIDR, err)
	}

	route := platform.Route{CIDR: cidr}
	switch routeSpec.Via {
	case "relay":
		route.Interface = m.ifName
		if isDefaultCIDR(cidr) {
			route.Metric = 0
		} else {
			route.Metric = 100
		}
	case "physical":
		info, err := m.network.LookupRoute(ctx, probeIPFromCIDR(cidr))
		if err != nil {
			return platform.Route{}, fmt.Errorf("resolve physical route %q: %w", routeSpec.CIDR, err)
		}
		if info != nil {
			route.Interface = info.Interface
			route.Gateway = info.Gateway
		}
		route.Metric = 10
	default:
		return platform.Route{}, fmt.Errorf("unsupported route target %q", routeSpec.Via)
	}
	return route, nil
}

func (m *Manager) currentDefaultRoute(ctx context.Context) (*platform.Route, error) {
	info, err := m.network.LookupRoute(ctx, net.ParseIP("8.8.8.8"))
	if err != nil {
		return nil, fmt.Errorf("lookup current default route: %w", err)
	}
	if info == nil || info.Interface == "" {
		return nil, nil
	}
	_, cidr, err := net.ParseCIDR("0.0.0.0/0")
	if err != nil {
		return nil, err
	}
	return &platform.Route{CIDR: cidr, Interface: info.Interface, Gateway: info.Gateway, Metric: 0}, nil
}

func isDefaultRoute(route platform.Route) bool {
	return route.CIDR != nil && isDefaultCIDR(route.CIDR)
}

func isDefaultCIDR(cidr *net.IPNet) bool {
	if cidr == nil {
		return false
	}
	ones, bits := cidr.Mask.Size()
	return ones == 0 && bits == 32
}

func routeKey(route platform.Route) string {
	gateway := ""
	if route.Gateway != nil {
		gateway = route.Gateway.String()
	}
	return fmt.Sprintf("%s|%s|%s|%d", route.CIDR.String(), route.Interface, gateway, route.Metric)
}

func routeOrder(route platform.Route) int {
	ones, bits := route.CIDR.Mask.Size()
	if route.Interface == "" {
		return 0
	}
	if ones == 0 && bits == 32 {
		return 2
	}
	return 1
}

func probeIPFromCIDR(cidr *net.IPNet) net.IP {
	if cidr == nil {
		return nil
	}
	base := cidr.IP.Mask(cidr.Mask)
	probe := append(net.IP(nil), base...)
	ones, bits := cidr.Mask.Size()
	if bits == 32 && ones < 32 {
		for index := len(probe) - 1; index >= 0; index-- {
			if probe[index] < 255 {
				probe[index]++
				break
			}
		}
	}
	return probe
}
