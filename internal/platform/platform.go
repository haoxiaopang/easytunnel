package platform

import (
	"context"
	"fmt"
	"net"
)

type DNSMode string

const (
	DNSModeLocal    DNSMode = "local"
	DNSModeOverride DNSMode = "override"
)

type TUNConfig struct {
	Name      string
	Address   net.IP
	PrefixLen int
	MTU       int
}

type Route struct {
	CIDR      *net.IPNet
	Interface string
	Gateway   net.IP
	Metric    int
}

type RouteInfo struct {
	Interface       string
	Gateway         net.IP
	PreferredSource net.IP
}

type DNSConfig struct {
	Mode    DNSMode
	Servers []string
}

type NATConfig struct {
	Enabled    bool
	Mode       NATMode
	Outbound   string
	SourceCIDR *net.IPNet
	ToSource   net.IP
}

type NATMode string

const (
	NATModeMasquerade NATMode = "masquerade"
	NATModeSNAT       NATMode = "snat"
)

type ForwardRuleConfig struct {
	Enabled    bool
	Inbound    string
	Outbound   string
	SourceCIDR *net.IPNet
}

type IPTunnelConfig struct {
	Name        string
	Local       net.IP
	Remote      net.IP
	AddressCIDR *net.IPNet
}

type NetworkManager interface {
	Initialize(context.Context) error
	CreateTUN(context.Context, TUNConfig) error
	RemoveInterface(context.Context, string) error
	SetInterfaceAddress(context.Context, string, net.IP, int) error
	InstallRoute(context.Context, Route) error
	RemoveRoute(context.Context, Route) error
	LookupRoute(context.Context, net.IP) (*RouteInfo, error)
	ApplyDNS(context.Context, DNSConfig) error
	RestoreDNS(context.Context) error
	ForwardingEnabled(context.Context) (bool, error)
	EnableForwarding(context.Context) error
	DisableForwarding(context.Context) error
	ApplyForwardRules(context.Context, ForwardRuleConfig) error
	RemoveForwardRules(context.Context, ForwardRuleConfig) error
	ApplyNAT(context.Context, NATConfig) error
	RemoveNAT(context.Context, NATConfig) error
	EnsureIPTunnel(context.Context, IPTunnelConfig) error
	RemoveIPTunnel(context.Context, string) error
	Close() error
}

type StubManager struct{}

func (StubManager) Initialize(context.Context) error              { return nil }
func (StubManager) CreateTUN(context.Context, TUNConfig) error    { return fmt.Errorf("not implemented") }
func (StubManager) RemoveInterface(context.Context, string) error { return nil }
func (StubManager) SetInterfaceAddress(context.Context, string, net.IP, int) error {
	return fmt.Errorf("not implemented")
}
func (StubManager) InstallRoute(context.Context, Route) error { return fmt.Errorf("not implemented") }
func (StubManager) RemoveRoute(context.Context, Route) error  { return fmt.Errorf("not implemented") }
func (StubManager) LookupRoute(context.Context, net.IP) (*RouteInfo, error) {
	return nil, fmt.Errorf("not implemented")
}
func (StubManager) ApplyDNS(context.Context, DNSConfig) error { return fmt.Errorf("not implemented") }
func (StubManager) RestoreDNS(context.Context) error          { return nil }
func (StubManager) ForwardingEnabled(context.Context) (bool, error) {
	return false, fmt.Errorf("not implemented")
}
func (StubManager) EnableForwarding(context.Context) error  { return fmt.Errorf("not implemented") }
func (StubManager) DisableForwarding(context.Context) error { return nil }
func (StubManager) ApplyForwardRules(context.Context, ForwardRuleConfig) error {
	return fmt.Errorf("not implemented")
}
func (StubManager) RemoveForwardRules(context.Context, ForwardRuleConfig) error { return nil }
func (StubManager) ApplyNAT(context.Context, NATConfig) error                   { return fmt.Errorf("not implemented") }
func (StubManager) RemoveNAT(context.Context, NATConfig) error                  { return nil }
func (StubManager) EnsureIPTunnel(context.Context, IPTunnelConfig) error {
	return fmt.Errorf("not implemented")
}
func (StubManager) RemoveIPTunnel(context.Context, string) error { return nil }
func (StubManager) Close() error                                 { return nil }
