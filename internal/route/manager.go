package route

import (
	"context"
	"fmt"
	"net"

	"easytunnel/internal/model"
	"easytunnel/internal/platform"
)

type Manager struct {
	network platform.NetworkManager
	ifName  string
}

func New(network platform.NetworkManager, ifName string) *Manager {
	return &Manager{network: network, ifName: ifName}
}

func (m *Manager) Apply(ctx context.Context, routes []model.RouteSpec) error {
	for _, routeSpec := range routes {
		route, err := m.toRoute(routeSpec)
		if err != nil {
			return err
		}
		if err := m.network.InstallRoute(ctx, route); err != nil {
			return fmt.Errorf("install route %s: %w", routeSpec.CIDR, err)
		}
	}
	return nil
}

func (m *Manager) toRoute(routeSpec model.RouteSpec) (platform.Route, error) {
	_, cidr, err := net.ParseCIDR(routeSpec.CIDR)
	if err != nil {
		return platform.Route{}, fmt.Errorf("parse cidr %q: %w", routeSpec.CIDR, err)
	}

	route := platform.Route{CIDR: cidr}
	switch routeSpec.Via {
	case "relay":
		route.Interface = m.ifName
		route.Metric = 100
	case "physical":
		route.Metric = 10
	default:
		return platform.Route{}, fmt.Errorf("unsupported route target %q", routeSpec.Via)
	}
	return route, nil
}