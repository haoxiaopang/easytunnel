package server

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"

	"easytunnel/internal/config"
	"easytunnel/internal/platform"
	"easytunnel/internal/wg"
)

type RelayManager struct {
	cfg        *config.ServerConfig
	store      *Store
	network    platform.NetworkManager
	privateKey string
	device     *wg.Device
	mu         sync.Mutex
	closed     bool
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
	if err := m.network.EnableForwarding(ctx); err != nil {
		return fmt.Errorf("enable ipv4 forwarding: %w", err)
	}
	return m.syncLocked(ctx)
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
	if m.device != nil {
		closeErr = m.device.Close()
		m.device = nil
	}
	if err := m.network.Close(); err != nil && closeErr == nil {
		closeErr = err
	}
	return closeErr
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
		return err
	}
	return nil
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
	peers, err := m.store.RelayPeers()
	if err != nil {
		return fmt.Errorf("load relay peers: %w", err)
	}
	wgPeers := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		wgPeers = append(wgPeers, wg.PeerConfig{
			PublicKey:           peer.WireGuardPublicKey,
			AllowedIPs:          []string{peer.VirtualIP + "/32"},
			PersistentKeepalive: 25,
		})
	}
	if err := m.device.ApplyConfig(wg.Config{
		InterfaceName: m.cfg.RelayInterfaceName,
		PrivateKey:    m.privateKey,
		ListenPort:    mustRelayListenPort(m.cfg.RelayEndpoint),
		Peers:         wgPeers,
	}); err != nil {
		return fmt.Errorf("apply relay peer config: %w", err)
	}
	if err := m.setRelayAddress(ctx); err != nil {
		return err
	}
	return nil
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
