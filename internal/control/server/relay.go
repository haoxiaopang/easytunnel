//go:build linux

package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
	"easytunnel/internal/platform"
	"easytunnel/internal/wg"
)

type RelayManager struct {
	cfg      *config.ServerConfig
	store    *Store
	overlay  *OverlayRelayManager
	exitPool *ExitRelayPool
	mu       sync.Mutex
	closed   bool
}

const (
	relayModeNormal   = "normal"
	relayModeSafeBase = "safe-baseline"
)

type RelayStatus struct {
	Mode              string `json:"mode"`
	Reason            string `json:"reason,omitempty"`
	AppliedPeerCount  int    `json:"applied_peer_count"`
	AppliedRouteCount int    `json:"applied_exit_route_count"`
	ExitInstanceCount int    `json:"exit_instance_count"`
	ForwardingManaged bool   `json:"forwarding_managed"`
}

type OverlayRelayManager struct {
	cfg               *config.ServerConfig
	network           platform.NetworkManager
	privateKey        string
	device            *wg.Device
	appliedPeers      []wg.PeerConfig
	forwardingManaged bool
}

type ExitRelayPool struct {
	cfg               *config.ServerConfig
	store             *Store
	appliedExitRoutes []relayExitRoute
	instances         map[string]*ExitRelayInstance
	mode              string
	modeReason        string
}

type ExitRelayInstance struct {
	ExitNodeID        string
	ExitNodeVirtualIP string
	AttachedClients   []ExitRelayClient
	Phase             string
	LastError         string
}

func NewRelayManager(cfg *config.ServerConfig, store *Store, privateKey string) (*RelayManager, error) {
	if cfg == nil {
		return nil, fmt.Errorf("server config is required")
	}
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	return &RelayManager{
		cfg:   cfg,
		store: store,
		overlay: &OverlayRelayManager{
			cfg:        cfg,
			network:    platform.NewNetworkManager("linux"),
			privateKey: privateKey,
		},
		exitPool: &ExitRelayPool{
			cfg:       cfg,
			store:     store,
			instances: make(map[string]*ExitRelayInstance),
			mode:      relayModeNormal,
		},
	}, nil
}

func (m *RelayManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return fmt.Errorf("relay manager is closed")
	}
	if err := m.overlay.Start(ctx); err != nil {
		rollbackErr := m.rollbackStartLocked(ctx)
		if rollbackErr != nil {
			return fmt.Errorf("start overlay relay: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("start overlay relay: %w", err)
	}
	if err := m.syncLocked(ctx); err != nil {
		if errors.Is(err, ErrExitNodeConflict) {
			return nil
		}
		rollbackErr := m.rollbackStartLocked(ctx)
		if rollbackErr != nil {
			return fmt.Errorf("start relay sync: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("start relay sync: %w", err)
	}
	return nil
}

func (m *RelayManager) Sync(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("relay manager is closed")
	}
	if err := m.overlay.EnsureDevice(ctx); err != nil {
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
	if err := m.exitPool.ClearManagedExitRoutes(); err != nil {
		closeErr = err
	}
	if err := m.overlay.Close(); err != nil && closeErr == nil {
		closeErr = err
	}
	m.exitPool.ResetMode()
	return closeErr
}

func (m *RelayManager) Status() RelayStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RelayStatus{
		Mode:              m.exitPool.mode,
		Reason:            m.exitPool.modeReason,
		AppliedPeerCount:  len(m.overlay.appliedPeers),
		AppliedRouteCount: m.exitPool.appliedRouteCount(),
		ExitInstanceCount: m.exitPool.instanceCount(),
		ForwardingManaged: m.overlay.forwardingManaged,
	}
}

func (m *RelayManager) EnrichConfigSnapshot(nodeID string, snapshot *model.ConfigResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if snapshot == nil {
		return nil
	}
	snapshot.SelectedExitTunnel = nil
	snapshot.HostedExitTunnels = nil
	if m.exitPool.useSingleExitCompatibilityPath() {
		return nil
	}
	selectedTunnel, err := m.selectedExitTunnelLocked(nodeID)
	if err != nil {
		return err
	}
	snapshot.SelectedExitTunnel = selectedTunnel
	hostedTunnels, err := m.hostedExitTunnelsLocked(snapshot.Self.ID)
	if err != nil {
		return err
	}
	snapshot.HostedExitTunnels = hostedTunnels
	return nil
}

func (m *RelayManager) selectedExitTunnelLocked(nodeID string) (*model.SelectedExitTunnel, error) {
	if m.exitPool.useSingleExitCompatibilityPath() {
		return nil, nil
	}
	selectedExitNodeID, enabled, err := m.store.selectedExitNode(nodeID)
	if err != nil {
		return nil, err
	}
	if !enabled || strings.TrimSpace(selectedExitNodeID) == "" {
		return nil, nil
	}
	exitNode, err := m.store.getNode(selectedExitNodeID)
	if err != nil {
		return nil, err
	}
	if exitNode == nil || strings.TrimSpace(exitNode.VirtualIP) == "" {
		return nil, nil
	}
	interfaceName, clientCIDR, exitCIDR := directExitTunnelSpec(nodeID, selectedExitNodeID)
	return &model.SelectedExitTunnel{
		TunnelID:        selectedExitNodeID,
		ExitNodeID:      selectedExitNodeID,
		InterfaceName:   interfaceName,
		PeerVirtualIP:   exitNode.VirtualIP,
		LocalTunnelCIDR: clientCIDR,
		PeerTunnelCIDR:  exitCIDR,
		RouteCIDRs:      []string{"0.0.0.0/0"},
	}, nil
}

func (m *RelayManager) hostedExitTunnelsLocked(nodeID string) ([]model.HostedExitTunnel, error) {
	if m.exitPool.useSingleExitCompatibilityPath() {
		return nil, nil
	}
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil
	}
	plan, err := m.store.ExitRelayPlanByExitNode(nodeID)
	if err != nil {
		return nil, err
	}
	if plan == nil || len(plan.AttachedClients) == 0 {
		return nil, nil
	}
	tunnels := make([]model.HostedExitTunnel, 0, len(plan.AttachedClients))
	for _, client := range plan.AttachedClients {
		if strings.TrimSpace(client.NodeID) == "" || strings.TrimSpace(client.VirtualIP) == "" {
			continue
		}
		interfaceName, clientCIDR, exitCIDR := directExitTunnelSpec(client.NodeID, nodeID)
		tunnels = append(tunnels, model.HostedExitTunnel{
			TunnelID:        client.NodeID,
			InterfaceName:   interfaceName,
			PeerVirtualIP:   client.VirtualIP,
			LocalTunnelCIDR: exitCIDR,
			PeerTunnelCIDR:  clientCIDR,
			ClientCIDRs:     []string{clientCIDRNetwork(clientCIDR)},
		})
	}
	if len(tunnels) == 0 {
		return nil, nil
	}
	return tunnels, nil
}

func directExitTunnelSpec(clientNodeID, exitNodeID string) (string, string, string) {
	key := clientNodeID + ":" + exitNodeID
	ifName := formatRelayInstanceInterfaceName("ett", relayInstanceIDSuffix(key, 12))
	hash := stableExitRelayHash(key)
	third := byte((hash >> 8) % 256)
	base := int((hash % 64) * 4)
	if base > 252 {
		base = 252
	}
	clientIP := net.IPv4(100, 96, third, byte(base+1)).String()
	exitIP := net.IPv4(100, 96, third, byte(base+2)).String()
	return ifName, clientIP + "/30", exitIP + "/30"
}

func clientCIDRNetwork(cidr string) string {
	_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil || network == nil {
		return cidr
	}
	return network.String()
}

func (m *RelayManager) rollbackStartLocked(ctx context.Context) error {
	var firstErr error
	if err := m.exitPool.ClearManagedExitRoutes(); err != nil {
		firstErr = err
	}
	if err := m.overlay.RollbackStart(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	m.exitPool.ResetMode()
	return firstErr
}

func (m *RelayManager) syncLocked(ctx context.Context) error {
	if err := m.exitPool.Sync(ctx, m.overlay); err != nil {
		return err
	}
	if m.exitPool.mode != relayModeNormal || m.exitPool.modeReason != "" {
		log.Printf("relay resumed normal mode: peers=%d exit-routes=%d", len(m.overlay.appliedPeers), m.exitPool.appliedRouteCount())
	}
	m.exitPool.setMode(relayModeNormal, "")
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

func replaceEndpointPort(endpoint string, port int) (string, error) {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse relay endpoint %q: %w", endpoint, err)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}
