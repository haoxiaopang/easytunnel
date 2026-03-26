//go:build linux

package server

import (
	"context"
	"fmt"
	"net"
	"strings"

	"easytunnel/internal/wg"

	"github.com/vishvananda/netlink"
)

var (
	newRelayWGDevice      = func(cfg wg.Config) (relayDevice, error) { return wg.New(cfg) }
	lookupRelayLinkByName = netlink.LinkByName
	deleteRelayLink       = netlink.LinkDel
)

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
	deviceCfg := wg.Config{
		InterfaceName: m.cfg.RelayInterfaceName,
		PrivateKey:    m.privateKey,
		ListenPort:    listenPort,
	}
	device, err := newRelayWGDevice(deviceCfg)
	if err != nil {
		if !isRelayDeviceExistsError(err) && !relayLinkPresent(m.cfg.RelayInterfaceName) {
			return fmt.Errorf("create relay wireguard device: %w", err)
		}
		if cleanupErr := cleanupResidualRelayLink(m.cfg.RelayInterfaceName); cleanupErr != nil {
			return fmt.Errorf("create relay wireguard device: %w (cleanup residual relay interface failed: %v)", err, cleanupErr)
		}
		device, err = newRelayWGDevice(deviceCfg)
		if err != nil {
			return fmt.Errorf("create relay wireguard device after cleanup: %w", err)
		}
	}
	m.device = device
	if err := m.setRelayAddress(ctx); err != nil {
		_ = device.Close()
		m.device = nil
		return err
	}
	return nil
}

func cleanupResidualRelayLink(ifName string) error {
	link, err := lookupRelayLinkByName(ifName)
	if err != nil {
		if isRelayLinkNotFound(err) {
			return nil
		}
		return fmt.Errorf("lookup residual relay interface %q: %w", ifName, err)
	}
	if err := deleteRelayLink(link); err != nil && !isRelayLinkNotFound(err) {
		return fmt.Errorf("delete residual relay interface %q: %w", ifName, err)
	}
	return nil
}

func relayLinkPresent(ifName string) bool {
	_, err := lookupRelayLinkByName(ifName)
	return err == nil
}

func isRelayDeviceExistsError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "file exists") || strings.Contains(message, "already exists")
}

func isRelayLinkNotFound(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "not found") || strings.Contains(message, "no such device") || strings.Contains(message, "link not found")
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

func (m *OverlayRelayManager) applyPeerConfig(peers []wg.PeerConfig) error {
	return m.device.ApplyConfig(wg.Config{
		InterfaceName: m.cfg.RelayInterfaceName,
		PrivateKey:    m.privateKey,
		ListenPort:    mustRelayListenPort(m.cfg.RelayEndpoint),
		Peers:         peers,
	})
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
