//go:build linux

package server

import (
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
)

const (
	relayExitTableMin = 20000
	relayExitTableMax = 20255
)

type relayExitRoute struct {
	SourceCIDR string
	Table      int
	Priority   int
}

func (m *ExitRelayPool) buildDesiredExitRoutes(selections []RelayExitSelection) ([]relayExitRoute, error) {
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

func relayExitRouteKey(route relayExitRoute) string {
	return fmt.Sprintf("%s|%d|%d", route.SourceCIDR, route.Table, route.Priority)
}
