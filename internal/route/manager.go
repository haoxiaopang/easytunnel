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
}

func New(network platform.NetworkManager, ifName string) *Manager {
	return &Manager{network: network, ifName: ifName}
}

func (m *Manager) Apply(ctx context.Context, routes []model.RouteSpec) error {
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

	installed := make([]platform.Route, 0, len(desired))
	for _, route := range desired {
		if err := m.network.InstallRoute(ctx, route); err != nil {
			for rollbackIndex := len(installed) - 1; rollbackIndex >= 0; rollbackIndex-- {
				rollbackRoute := installed[rollbackIndex]
				if removeErr := m.network.RemoveRoute(ctx, rollbackRoute); removeErr != nil {
					return fmt.Errorf("install route %s: %w (rollback failed for %s: %v)", route.CIDR.String(), err, rollbackRoute.CIDR.String(), removeErr)
				}
			}
			return fmt.Errorf("install route %s: %w", route.CIDR.String(), err)
		}
		installed = append(installed, route)
	}

	desiredSet := make(map[string]struct{}, len(desired))
	for _, route := range desired {
		desiredSet[routeKey(route)] = struct{}{}
	}

	for index := len(m.applied) - 1; index >= 0; index-- {
		route := m.applied[index]
		if _, ok := desiredSet[routeKey(route)]; ok {
			continue
		}
		if err := m.network.RemoveRoute(ctx, route); err != nil {
			return fmt.Errorf("remove route %s: %w", route.CIDR.String(), err)
		}
	}

	if !hasRelayDefault && m.defaultFallback != nil {
		if err := m.network.InstallRoute(ctx, *m.defaultFallback); err != nil {
			return fmt.Errorf("restore default route %s: %w", m.defaultFallback.CIDR.String(), err)
		}
		m.defaultFallback = nil
	}

	m.applied = append(m.applied[:0], desired...)
	return nil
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
