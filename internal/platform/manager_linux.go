//go:build linux

package platform

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

func (m *linuxManager) RemoveInterface(_ context.Context, ifName string) error {
	if strings.TrimSpace(ifName) == "" {
		return nil
	}
	link, err := netlink.LinkByName(ifName)
	if err != nil {
		if isLinkNotFound(err) {
			return nil
		}
		return fmt.Errorf("lookup interface %q: %w", ifName, err)
	}
	if err := netlink.LinkDel(link); err != nil && !isLinkNotFound(err) {
		return fmt.Errorf("delete interface %q: %w", ifName, err)
	}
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
	if route.CIDR != nil && route.Gateway != nil && !isDefaultCIDR(route.CIDR) && route.CIDR.Contains(route.Gateway) {
		entry.Gw = nil
	}
	if linkIndex > 0 && entry.Gw == nil {
		entry.Scope = netlink.SCOPE_LINK
	}
	return entry
}

func isDefaultCIDR(cidr *net.IPNet) bool {
	if cidr == nil {
		return false
	}
	ones, bits := cidr.Mask.Size()
	return ones == 0 && bits == 32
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
	if selected.Src != nil {
		info.PreferredSource = append(net.IP(nil), selected.Src...)
	}
	if selected.LinkIndex > 0 {
		link, err := netlink.LinkByIndex(selected.LinkIndex)
		if err != nil {
			return nil, fmt.Errorf("lookup link by index %d: %w", selected.LinkIndex, err)
		}
		info.Interface = link.Attrs().Name
		if info.PreferredSource == nil {
			info.PreferredSource, err = firstIPv4Addr(link)
			if err != nil {
				return nil, fmt.Errorf("lookup preferred source on %q: %w", info.Interface, err)
			}
		}
	}
	return info, nil
}

func firstIPv4Addr(link netlink.Link) (net.IP, error) {
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return nil, err
	}
	for _, addr := range addrs {
		if addr.IP == nil || addr.IP.IsLoopback() {
			continue
		}
		return append(net.IP(nil), addr.IP...), nil
	}
	return nil, nil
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
	desiredRule, err := natRuleSpec(cfg)
	if err != nil {
		return err
	}
	if err := removeConflictingNATRules(cfg, desiredRule); err != nil {
		return err
	}
	if err := ensureIPTablesRule("nat", "POSTROUTING", desiredRule); err != nil {
		return fmt.Errorf("apply nat rule: %w", err)
	}
	return nil
}

func (m *linuxManager) RemoveNAT(_ context.Context, cfg NATConfig) error {
	if cfg.Outbound == "" || cfg.SourceCIDR == nil {
		return nil
	}
	if err := removeManagedNATRules(cfg); err != nil {
		return fmt.Errorf("remove nat rule: %w", err)
	}
	return nil
}

func (m *linuxManager) EnsureIPTunnel(_ context.Context, cfg IPTunnelConfig) error {
	if strings.TrimSpace(cfg.Name) == "" {
		return fmt.Errorf("ip tunnel name is required")
	}
	if cfg.Local == nil || cfg.Remote == nil {
		return fmt.Errorf("ip tunnel local and remote addresses are required")
	}
	link, err := netlink.LinkByName(cfg.Name)
	if err != nil {
		tunnel := &netlink.Iptun{
			LinkAttrs: netlink.LinkAttrs{Name: cfg.Name},
			Local:     cfg.Local,
			Remote:    cfg.Remote,
		}
		if addErr := netlink.LinkAdd(tunnel); addErr != nil && !isLinkExists(addErr) {
			return fmt.Errorf("create ip tunnel %q: %w", cfg.Name, addErr)
		}
		link, err = netlink.LinkByName(cfg.Name)
		if err != nil {
			return fmt.Errorf("lookup ip tunnel %q: %w", cfg.Name, err)
		}
	}
	if cfg.AddressCIDR != nil {
		addrNet := &net.IPNet{IP: append(net.IP(nil), cfg.AddressCIDR.IP...), Mask: cfg.AddressCIDR.Mask}
		addr := &netlink.Addr{IPNet: addrNet}
		if err := netlink.AddrReplace(link, addr); err != nil {
			return fmt.Errorf("assign ip tunnel address on %q: %w", cfg.Name, err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("set ip tunnel %q up: %w", cfg.Name, err)
	}
	return nil
}

func (m *linuxManager) RemoveIPTunnel(_ context.Context, ifName string) error {
	if strings.TrimSpace(ifName) == "" {
		return nil
	}
	link, err := netlink.LinkByName(ifName)
	if err != nil {
		if isLinkNotFound(err) {
			return nil
		}
		return fmt.Errorf("lookup ip tunnel %q: %w", ifName, err)
	}
	if err := netlink.LinkDel(link); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such device") {
		return fmt.Errorf("delete ip tunnel %q: %w", ifName, err)
	}
	return nil
}

func natRuleSpec(cfg NATConfig) ([]string, error) {
	base := []string{"-s", cfg.SourceCIDR.String(), "-o", cfg.Outbound}
	switch cfg.Mode {
	case "", NATModeMasquerade:
		return append(base, "-j", "MASQUERADE"), nil
	case NATModeSNAT:
		if cfg.ToSource == nil {
			return nil, fmt.Errorf("nat mode snat requires to-source address")
		}
		return append(base, "-j", "SNAT", "--to-source", cfg.ToSource.String()), nil
	default:
		return nil, fmt.Errorf("unsupported nat mode %q", cfg.Mode)
	}
}

func removeConflictingNATRules(cfg NATConfig, desiredRule []string) error {
	rules, err := managedNATDeleteSpecs(cfg)
	if err != nil {
		return err
	}
	for _, deleteSpec := range rules {
		if equalStringSlices(deleteSpec, desiredRule) {
			continue
		}
		if err := deleteIPTablesRule("nat", "POSTROUTING", deleteSpec); err != nil {
			return err
		}
	}
	return nil
}

func removeManagedNATRules(cfg NATConfig) error {
	rules, err := managedNATDeleteSpecs(cfg)
	if err != nil {
		return err
	}
	for _, deleteSpec := range rules {
		if err := deleteIPTablesRule("nat", "POSTROUTING", deleteSpec); err != nil {
			return err
		}
	}
	return nil
}

func managedNATDeleteSpecs(cfg NATConfig) ([][]string, error) {
	output, err := runIPTables("-t", "nat", "-S", "POSTROUTING")
	if err != nil {
		return nil, fmt.Errorf("list nat rules: %w: %s", err, strings.TrimSpace(string(output)))
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	var rules [][]string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || !strings.HasPrefix(line, "-A POSTROUTING ") {
			continue
		}
		fields := strings.Fields(line)
		if matchesManagedNATRule(fields, cfg) {
			deleteSpec := append([]string(nil), fields[2:]...)
			rules = append(rules, deleteSpec)
		}
	}
	return rules, nil
}

func matchesManagedNATRule(fields []string, cfg NATConfig) bool {
	if len(fields) < 3 || fields[0] != "-A" || fields[1] != "POSTROUTING" {
		return false
	}
	hasSource := false
	hasOutbound := false
	hasTarget := false
	for index := 2; index < len(fields); index++ {
		switch fields[index] {
		case "-s":
			if index+1 < len(fields) && fields[index+1] == cfg.SourceCIDR.String() {
				hasSource = true
			}
			index++
		case "-o":
			if index+1 < len(fields) && fields[index+1] == cfg.Outbound {
				hasOutbound = true
			}
			index++
		case "-j":
			if index+1 < len(fields) && (fields[index+1] == "MASQUERADE" || fields[index+1] == "SNAT") {
				hasTarget = true
			}
			index++
		}
	}
	return hasSource && hasOutbound && hasTarget
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func ensureIPTablesRule(table, chain string, ruleSpec []string) error {
	checkArgs := []string{"-t", table, "-C", chain}
	checkArgs = append(checkArgs, ruleSpec...)
	if _, err := runIPTables(checkArgs...); err == nil {
		return nil
	}
	addArgs := []string{"-t", table, "-A", chain}
	addArgs = append(addArgs, ruleSpec...)
	if output, err := runIPTables(addArgs...); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func deleteIPTablesRule(table, chain string, ruleSpec []string) error {
	checkArgs := []string{"-t", table, "-C", chain}
	checkArgs = append(checkArgs, ruleSpec...)
	if _, err := runIPTables(checkArgs...); err != nil {
		return nil
	}
	deleteArgs := []string{"-t", table, "-D", chain}
	deleteArgs = append(deleteArgs, ruleSpec...)
	if output, err := runIPTables(deleteArgs...); err != nil {
		trimmed := strings.TrimSpace(string(output))
		lowered := strings.ToLower(trimmed)
		if trimmed == "" || strings.Contains(lowered, "no chain") || strings.Contains(lowered, "bad rule") {
			return nil
		}
		return fmt.Errorf("%w: %s", err, trimmed)
	}
	return nil
}

func runIPTables(args ...string) ([]byte, error) {
	binaryPath, err := resolveIPTablesBinary()
	if err != nil {
		return nil, err
	}
	return exec.Command(binaryPath, args...).CombinedOutput()
}

func resolveIPTablesBinary() (string, error) {
	return resolveIPTablesBinaryFromCandidates([]string{
		"iptables",
		"iptables-nft",
		"/usr/sbin/iptables",
		"/usr/sbin/iptables-nft",
		"/sbin/iptables",
		"/sbin/iptables-nft",
	})
}

func resolveIPTablesBinaryFromCandidates(candidates []string) (string, error) {
	for _, candidate := range candidates {
		if strings.Contains(candidate, string(filepath.Separator)) {
			if _, err := os.Stat(candidate); err == nil {
				return candidate, nil
			}
			continue
		}
		resolved, err := exec.LookPath(candidate)
		if err == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("iptables compatible binary not found; install iptables or iptables-nft, or ensure /usr/sbin is in PATH")
}

func isLinkExists(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "file exists") || strings.Contains(message, "object already exists")
}

func (m *linuxManager) Close() error {
	return nil
}
