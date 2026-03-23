//go:build linux

package platform

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink"
)

type linuxManager struct{}

func NewNetworkManager(target string) NetworkManager {
	if target == "" || strings.EqualFold(target, "linux") {
		return &linuxManager{}
	}
	return StubManager{}
}

func (m *linuxManager) Initialize(context.Context) error {
	return nil
}

func (m *linuxManager) CreateTUN(context.Context, TUNConfig) error {
	return nil
}

func (m *linuxManager) SetInterfaceAddress(_ context.Context, ifName string, address net.IP, prefixLen int) error {
	link, err := netlink.LinkByName(ifName)
	if err != nil {
		return fmt.Errorf("lookup link %q: %w", ifName, err)
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: address, Mask: net.CIDRMask(prefixLen, 32)}}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("set addr on %q: %w", ifName, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("set link up %q: %w", ifName, err)
	}
	return nil
}

func (m *linuxManager) InstallRoute(_ context.Context, route Route) error {
	linkIndex := 0
	if route.Interface != "" {
		link, err := netlink.LinkByName(route.Interface)
		if err != nil {
			return fmt.Errorf("lookup route interface %q: %w", route.Interface, err)
		}
		linkIndex = link.Attrs().Index
	}
	entry := buildNetlinkRoute(route, linkIndex)
	if err := netlink.RouteReplace(&entry); err != nil {
		return fmt.Errorf("replace route %s: %w", route.CIDR.String(), err)
	}
	return nil
}

func (m *linuxManager) RemoveRoute(_ context.Context, route Route) error {
	linkIndex := 0
	if route.Interface != "" {
		link, err := netlink.LinkByName(route.Interface)
		if err != nil {
			if isLinkNotFound(err) {
				return nil
			}
			return fmt.Errorf("lookup route interface %q: %w", route.Interface, err)
		}
		linkIndex = link.Attrs().Index
	}
	entry := buildNetlinkRoute(route, linkIndex)
	if err := netlink.RouteDel(&entry); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such process") {
		return fmt.Errorf("delete route %s: %w", route.CIDR.String(), err)
	}
	return nil
}

func buildNetlinkRoute(route Route, linkIndex int) netlink.Route {
	entry := netlink.Route{Dst: route.CIDR, LinkIndex: linkIndex, Gw: route.Gateway, Priority: route.Metric}
	if route.CIDR != nil && route.Gateway != nil && route.CIDR.Contains(route.Gateway) {
		entry.Gw = nil
	}
	if linkIndex > 0 && entry.Gw == nil {
		entry.Scope = netlink.SCOPE_LINK
	}
	return entry
}

func (m *linuxManager) LookupRoute(_ context.Context, destination net.IP) (*RouteInfo, error) {
	routes, err := netlink.RouteGet(destination)
	if err != nil {
		return nil, fmt.Errorf("lookup route to %s: %w", destination.String(), err)
	}
	if len(routes) == 0 {
		return nil, fmt.Errorf("no route to %s", destination.String())
	}
	selected := routes[0]
	info := &RouteInfo{Gateway: selected.Gw}
	if selected.LinkIndex > 0 {
		link, err := netlink.LinkByIndex(selected.LinkIndex)
		if err != nil {
			return nil, fmt.Errorf("lookup link by index %d: %w", selected.LinkIndex, err)
		}
		info.Interface = link.Attrs().Name
	}
	return info, nil
}

func isLinkNotFound(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "link not found") || strings.Contains(message, "not found") || strings.Contains(message, "no such device")
}

func (m *linuxManager) ApplyDNS(_ context.Context, cfg DNSConfig) error {
	if cfg.Mode == DNSModeLocal {
		return nil
	}
	return fmt.Errorf("dns override not implemented")
}

func (m *linuxManager) RestoreDNS(context.Context) error {
	return nil
}

func (m *linuxManager) ForwardingEnabled(context.Context) (bool, error) {
	data, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(data)) == "1", nil
}

func (m *linuxManager) EnableForwarding(context.Context) error {
	return os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o644)
}

func (m *linuxManager) DisableForwarding(context.Context) error {
	return os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("0\n"), 0o644)
}

func (m *linuxManager) ApplyForwardRules(_ context.Context, cfg ForwardRuleConfig) error {
	if !cfg.Enabled || cfg.Inbound == "" || cfg.Outbound == "" || cfg.SourceCIDR == nil {
		return nil
	}
	if err := ensureIPTablesRule("filter", "FORWARD", []string{"-i", cfg.Inbound, "-o", cfg.Outbound, "-s", cfg.SourceCIDR.String(), "-j", "ACCEPT"}); err != nil {
		return fmt.Errorf("apply forward rule: %w", err)
	}
	if err := ensureIPTablesRule("filter", "FORWARD", []string{"-i", cfg.Outbound, "-o", cfg.Inbound, "-d", cfg.SourceCIDR.String(), "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"}); err != nil {
		return fmt.Errorf("apply reverse forward rule: %w", err)
	}
	return nil
}

func (m *linuxManager) RemoveForwardRules(_ context.Context, cfg ForwardRuleConfig) error {
	if cfg.Inbound == "" || cfg.Outbound == "" || cfg.SourceCIDR == nil {
		return nil
	}
	var firstErr error
	if err := deleteIPTablesRule("filter", "FORWARD", []string{"-i", cfg.Outbound, "-o", cfg.Inbound, "-d", cfg.SourceCIDR.String(), "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"}); err != nil {
		firstErr = fmt.Errorf("remove reverse forward rule: %w", err)
	}
	if err := deleteIPTablesRule("filter", "FORWARD", []string{"-i", cfg.Inbound, "-o", cfg.Outbound, "-s", cfg.SourceCIDR.String(), "-j", "ACCEPT"}); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("remove forward rule: %w", err)
	}
	return firstErr
}

func (m *linuxManager) ApplyNAT(_ context.Context, cfg NATConfig) error {
	if !cfg.Enabled || cfg.Outbound == "" || cfg.SourceCIDR == nil {
		return nil
	}
	if err := ensureIPTablesRule("nat", "POSTROUTING", []string{"-s", cfg.SourceCIDR.String(), "-o", cfg.Outbound, "-j", "MASQUERADE"}); err != nil {
		return fmt.Errorf("apply nat rule: %w", err)
	}
	return nil
}

func (m *linuxManager) RemoveNAT(_ context.Context, cfg NATConfig) error {
	if cfg.Outbound == "" || cfg.SourceCIDR == nil {
		return nil
	}
	if err := deleteIPTablesRule("nat", "POSTROUTING", []string{"-s", cfg.SourceCIDR.String(), "-o", cfg.Outbound, "-j", "MASQUERADE"}); err != nil {
		return fmt.Errorf("remove nat rule: %w", err)
	}
	return nil
}

func ensureIPTablesRule(table, chain string, ruleSpec []string) error {
	checkArgs := []string{"-t", table, "-C", chain}
	checkArgs = append(checkArgs, ruleSpec...)
	if err := exec.Command("iptables", checkArgs...).Run(); err == nil {
		return nil
	}
	addArgs := []string{"-t", table, "-A", chain}
	addArgs = append(addArgs, ruleSpec...)
	if output, err := exec.Command("iptables", addArgs...).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func deleteIPTablesRule(table, chain string, ruleSpec []string) error {
	checkArgs := []string{"-t", table, "-C", chain}
	checkArgs = append(checkArgs, ruleSpec...)
	if err := exec.Command("iptables", checkArgs...).Run(); err != nil {
		return nil
	}
	deleteArgs := []string{"-t", table, "-D", chain}
	deleteArgs = append(deleteArgs, ruleSpec...)
	if output, err := exec.Command("iptables", deleteArgs...).CombinedOutput(); err != nil {
		trimmed := strings.TrimSpace(string(output))
		lowered := strings.ToLower(trimmed)
		if trimmed == "" || strings.Contains(lowered, "no chain") || strings.Contains(lowered, "bad rule") {
			return nil
		}
		return fmt.Errorf("%w: %s", err, trimmed)
	}
	return nil
}

func (m *linuxManager) Close() error {
	return nil
}
