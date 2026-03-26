//go:build linux

package server

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"easytunnel/internal/config"
	"easytunnel/internal/platform"
	"easytunnel/internal/wg"

	"github.com/vishvananda/netlink"
)

func TestOverlayStartDoesNotManageExistingForwarding(t *testing.T) {
	network := &fakeRelayNetworkManager{forwardingEnabled: true}
	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey: "dummy-private-key",
		network:    network,
		device:     &fakeRelayDevice{},
	}

	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("start overlay relay with pre-enabled forwarding: %v", err)
	}
	if manager.forwardingManaged {
		t.Fatalf("forwarding should not be marked as managed when already enabled")
	}
	if network.enableForwardingCalls != 0 {
		t.Fatalf("unexpected enable forwarding calls: got=%d want=0", network.enableForwardingCalls)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("close overlay relay: %v", err)
	}
	if network.disableForwardingCalls != 0 {
		t.Fatalf("unexpected disable forwarding calls: got=%d want=0", network.disableForwardingCalls)
	}
}

func TestOverlayRollbackStartDisablesManagedForwarding(t *testing.T) {
	network := &fakeRelayNetworkManager{}
	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey:        "dummy-private-key",
		network:           network,
		device:            &fakeRelayDevice{},
		forwardingManaged: true,
	}

	if err := manager.RollbackStart(context.Background()); err != nil {
		t.Fatalf("rollback start: %v", err)
	}
	if network.disableForwardingCalls != 1 {
		t.Fatalf("unexpected disable forwarding calls: got=%d want=1", network.disableForwardingCalls)
	}
	if manager.forwardingManaged {
		t.Fatalf("forwarding ownership should be cleared after rollback")
	}
	if manager.device != nil {
		t.Fatalf("relay device should be cleared after rollback")
	}
}

func TestOverlayRollbackStartReturnsDisableForwardingFailure(t *testing.T) {
	network := &fakeRelayNetworkManager{disableForwardingErr: fmt.Errorf("disable failed")}
	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey:        "dummy-private-key",
		network:           network,
		device:            &fakeRelayDevice{},
		forwardingManaged: true,
	}

	err := manager.RollbackStart(context.Background())
	if err == nil {
		t.Fatalf("expected rollback disable forwarding failure")
	}
	if !strings.Contains(err.Error(), "disable failed") {
		t.Fatalf("unexpected rollback error: %v", err)
	}
	if network.disableForwardingCalls != 1 {
		t.Fatalf("unexpected disable forwarding calls: got=%d want=1", network.disableForwardingCalls)
	}
	if manager.forwardingManaged {
		t.Fatalf("forwarding ownership should be cleared even when disable fails")
	}
}

func TestOverlayCloseReturnsDisableForwardingFailureButClosesResources(t *testing.T) {
	device := &fakeRelayDevice{}
	network := &fakeRelayNetworkManager{disableForwardingErr: fmt.Errorf("disable failed")}
	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey:        "dummy-private-key",
		network:           network,
		device:            device,
		forwardingManaged: true,
	}

	err := manager.Close()
	if err == nil {
		t.Fatalf("expected close to return disable forwarding failure")
	}
	if !strings.Contains(err.Error(), "disable failed") {
		t.Fatalf("unexpected close error: %v", err)
	}
	if network.disableForwardingCalls != 1 {
		t.Fatalf("unexpected disable forwarding calls: got=%d want=1", network.disableForwardingCalls)
	}
	if network.closeCalls != 1 {
		t.Fatalf("network manager should still be closed: got=%d want=1", network.closeCalls)
	}
	if device.closeCalls != 1 {
		t.Fatalf("relay device should still be closed: got=%d want=1", device.closeCalls)
	}
	if manager.forwardingManaged {
		t.Fatalf("forwarding ownership should be cleared during close")
	}
	if manager.device != nil {
		t.Fatalf("relay device should be cleared during close")
	}
}

func TestEnsureDeviceCleansResidualRelayInterfaceAndRetries(t *testing.T) {
	originalNewRelayWGDevice := newRelayWGDevice
	originalLookupRelayLinkByName := lookupRelayLinkByName
	originalDeleteRelayLink := deleteRelayLink
	defer func() {
		newRelayWGDevice = originalNewRelayWGDevice
		lookupRelayLinkByName = originalLookupRelayLinkByName
		deleteRelayLink = originalDeleteRelayLink
	}()

	createCalls := 0
	newRelayWGDevice = func(cfg wg.Config) (relayDevice, error) {
		createCalls++
		if createCalls == 1 {
			return nil, fmt.Errorf("create tun %q: file exists", cfg.InterfaceName)
		}
		return &fakeRelayDevice{}, nil
	}
	lookupCalled := false
	deleteCalled := false
	lookupRelayLinkByName = func(name string) (netlink.Link, error) {
		lookupCalled = true
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}
	deleteRelayLink = func(link netlink.Link) error {
		deleteCalled = true
		return nil
	}

	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey: "dummy-private-key",
		network:    &fakeRelayNetworkManager{},
	}

	if err := manager.EnsureDevice(context.Background()); err != nil {
		t.Fatalf("ensure device with residual cleanup: %v", err)
	}
	if createCalls != 2 {
		t.Fatalf("unexpected create attempts: got=%d want=2", createCalls)
	}
	if !lookupCalled || !deleteCalled {
		t.Fatalf("residual relay interface cleanup was not triggered")
	}
	if manager.device == nil {
		t.Fatalf("expected relay device to be assigned after retry")
	}
}

func TestEnsureDeviceReturnsCleanupFailureWhenResidualRelayDeleteFails(t *testing.T) {
	originalNewRelayWGDevice := newRelayWGDevice
	originalLookupRelayLinkByName := lookupRelayLinkByName
	originalDeleteRelayLink := deleteRelayLink
	defer func() {
		newRelayWGDevice = originalNewRelayWGDevice
		lookupRelayLinkByName = originalLookupRelayLinkByName
		deleteRelayLink = originalDeleteRelayLink
	}()

	newRelayWGDevice = func(cfg wg.Config) (relayDevice, error) {
		return nil, fmt.Errorf("create tun %q: file exists", cfg.InterfaceName)
	}
	lookupRelayLinkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}
	deleteRelayLink = func(netlink.Link) error {
		return fmt.Errorf("permission denied")
	}

	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey: "dummy-private-key",
		network:    &fakeRelayNetworkManager{},
	}

	err := manager.EnsureDevice(context.Background())
	if err == nil {
		t.Fatalf("expected cleanup failure")
	}
	if got := err.Error(); got == "" || !containsAll(got, "cleanup residual relay interface failed", "permission denied") {
		t.Fatalf("unexpected cleanup failure error: %v", err)
	}
	if manager.device != nil {
		t.Fatalf("device should not be assigned after cleanup failure")
	}
}

func TestEnsureDeviceRetriesWhenCreateFailsButResidualLinkExists(t *testing.T) {
	originalNewRelayWGDevice := newRelayWGDevice
	originalLookupRelayLinkByName := lookupRelayLinkByName
	originalDeleteRelayLink := deleteRelayLink
	defer func() {
		newRelayWGDevice = originalNewRelayWGDevice
		lookupRelayLinkByName = originalLookupRelayLinkByName
		deleteRelayLink = originalDeleteRelayLink
	}()

	createCalls := 0
	newRelayWGDevice = func(cfg wg.Config) (relayDevice, error) {
		createCalls++
		if createCalls == 1 {
			return nil, fmt.Errorf("create tun %q: invalid argument", cfg.InterfaceName)
		}
		return &fakeRelayDevice{}, nil
	}
	lookupCalls := 0
	lookupRelayLinkByName = func(name string) (netlink.Link, error) {
		lookupCalls++
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}
	deleteCalls := 0
	deleteRelayLink = func(netlink.Link) error {
		deleteCalls++
		return nil
	}

	manager := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey: "dummy-private-key",
		network:    &fakeRelayNetworkManager{},
	}

	if err := manager.EnsureDevice(context.Background()); err != nil {
		t.Fatalf("ensure device with residual link after invalid argument: %v", err)
	}
	if createCalls != 2 {
		t.Fatalf("unexpected create attempts: got=%d want=2", createCalls)
	}
	if lookupCalls == 0 || deleteCalls != 1 {
		t.Fatalf("expected residual link lookup and delete, got lookup=%d delete=%d", lookupCalls, deleteCalls)
	}
}

func TestApplyDesiredStateRestoresPreviousPeersOnAddressFailure(t *testing.T) {
	pool := &ExitTunnelPool{}
	device := &recordingRelayDevice{}
	overlay := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey:   "dummy-private-key",
		device:       device,
		network:      &fakeRelayNetworkManager{setInterfaceAddressErr: fmt.Errorf("boom")},
		appliedPeers: []wg.PeerConfig{{PublicKey: "old-peer", AllowedIPs: []string{"10.10.0.2/32"}}},
	}
	desiredPeers := []wg.PeerConfig{{PublicKey: "new-peer", AllowedIPs: []string{"10.10.0.3/32"}}}

	err := pool.applyDesiredState(context.Background(), overlay, desiredPeers)
	if err == nil {
		t.Fatalf("expected address apply failure")
	}
	if got := err.Error(); got == "" || !containsAll(got, "set relay interface address", "boom") {
		t.Fatalf("unexpected address failure: %v", err)
	}
	if len(device.appliedConfigs) != 2 {
		t.Fatalf("expected peer apply and rollback apply, got=%d", len(device.appliedConfigs))
	}
	if got := firstPeerKey(device.appliedConfigs[0]); got != "new-peer" {
		t.Fatalf("first applied peer config mismatch: got=%q", got)
	}
	if got := firstPeerKey(device.appliedConfigs[1]); got != "old-peer" {
		t.Fatalf("rollback peer config mismatch: got=%q", got)
	}
	if got := overlay.appliedPeers[0].PublicKey; got != "old-peer" {
		t.Fatalf("overlay peers not restored after address failure: got=%q", got)
	}
}

func TestApplyDesiredStateReportsRollbackFailureWhenAddressFailureAndPeerRestoreFails(t *testing.T) {
	pool := &ExitTunnelPool{}
	device := &recordingRelayDevice{applyErrors: []error{nil, fmt.Errorf("restore failed")}}
	overlay := &OverlayRelayManager{
		cfg: &config.ServerConfig{
			RelayInterfaceName: "etrelay0",
			RelayEndpoint:      "127.0.0.1:52820",
			RelayVirtualIP:     "10.10.0.1",
			NetworkCIDR:        "10.10.0.0/24",
		},
		privateKey:   "dummy-private-key",
		device:       device,
		network:      &fakeRelayNetworkManager{setInterfaceAddressErr: fmt.Errorf("boom")},
		appliedPeers: []wg.PeerConfig{{PublicKey: "old-peer", AllowedIPs: []string{"10.10.0.2/32"}}},
	}

	err := pool.applyDesiredState(context.Background(), overlay, []wg.PeerConfig{{PublicKey: "new-peer", AllowedIPs: []string{"10.10.0.3/32"}}})
	if err == nil {
		t.Fatalf("expected rollback failure")
	}
	if got := err.Error(); got == "" || !containsAll(got, "rollback peers failed", "restore failed") {
		t.Fatalf("unexpected rollback failure error: %v", err)
	}
}

type fakeRelayDevice struct {
	closeCalls int
	closeErr   error
}

func (f *fakeRelayDevice) ApplyConfig(wg.Config) error { return nil }
func (f *fakeRelayDevice) Close() error {
	f.closeCalls++
	return f.closeErr
}

type recordingRelayDevice struct {
	appliedConfigs []wg.Config
	applyErrors    []error
	applyCalls     int
}

func (d *recordingRelayDevice) ApplyConfig(cfg wg.Config) error {
	d.appliedConfigs = append(d.appliedConfigs, cfg)
	if d.applyCalls < len(d.applyErrors) {
		err := d.applyErrors[d.applyCalls]
		d.applyCalls++
		return err
	}
	d.applyCalls++
	return nil
}

func (d *recordingRelayDevice) Close() error { return nil }

type fakeRelayNetworkManager struct {
	forwardingEnabled      bool
	forwardingEnabledErr   error
	enableForwardingErr    error
	disableForwardingErr   error
	setInterfaceAddressErr error
	enableForwardingCalls  int
	disableForwardingCalls int
	closeCalls             int
}

func (f *fakeRelayNetworkManager) Initialize(context.Context) error                    { return nil }
func (f *fakeRelayNetworkManager) CreateTUN(context.Context, platform.TUNConfig) error { return nil }
func (f *fakeRelayNetworkManager) RemoveInterface(context.Context, string) error       { return nil }
func (f *fakeRelayNetworkManager) SetInterfaceAddress(context.Context, string, net.IP, int) error {
	return f.setInterfaceAddressErr
}
func (f *fakeRelayNetworkManager) InstallRoute(context.Context, platform.Route) error { return nil }
func (f *fakeRelayNetworkManager) RemoveRoute(context.Context, platform.Route) error  { return nil }
func (f *fakeRelayNetworkManager) LookupRoute(context.Context, net.IP) (*platform.RouteInfo, error) {
	return nil, nil
}
func (f *fakeRelayNetworkManager) ApplyDNS(context.Context, platform.DNSConfig) error { return nil }
func (f *fakeRelayNetworkManager) RestoreDNS(context.Context) error                   { return nil }
func (f *fakeRelayNetworkManager) ForwardingEnabled(context.Context) (bool, error) {
	return f.forwardingEnabled, f.forwardingEnabledErr
}
func (f *fakeRelayNetworkManager) EnableForwarding(context.Context) error {
	f.enableForwardingCalls++
	if f.enableForwardingErr == nil {
		f.forwardingEnabled = true
	}
	return f.enableForwardingErr
}
func (f *fakeRelayNetworkManager) DisableForwarding(context.Context) error {
	f.disableForwardingCalls++
	if f.disableForwardingErr == nil {
		f.forwardingEnabled = false
	}
	return f.disableForwardingErr
}
func (f *fakeRelayNetworkManager) ApplyForwardRules(context.Context, platform.ForwardRuleConfig) error {
	return nil
}
func (f *fakeRelayNetworkManager) RemoveForwardRules(context.Context, platform.ForwardRuleConfig) error {
	return nil
}
func (f *fakeRelayNetworkManager) ApplyNAT(context.Context, platform.NATConfig) error  { return nil }
func (f *fakeRelayNetworkManager) RemoveNAT(context.Context, platform.NATConfig) error { return nil }
func (f *fakeRelayNetworkManager) EnsureIPTunnel(context.Context, platform.IPTunnelConfig) error {
	return nil
}
func (f *fakeRelayNetworkManager) RemoveIPTunnel(context.Context, string) error { return nil }
func (f *fakeRelayNetworkManager) Close() error {
	f.closeCalls++
	return nil
}

func firstPeerKey(cfg wg.Config) string {
	if len(cfg.Peers) == 0 {
		return ""
	}
	return cfg.Peers[0].PublicKey
}

func containsAll(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}
