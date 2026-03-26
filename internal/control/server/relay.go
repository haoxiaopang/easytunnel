//go:build linux

package server

import (
	"context"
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
	cfg         *config.ServerConfig
	store       *Store
	overlay     *OverlayRelayManager
	exitTunnels *ExitTunnelPool
	mu          sync.Mutex
	closed      bool
}

const relayModeNormal = "normal"

type RelayStatus struct {
	Mode              string `json:"mode"`
	Reason            string `json:"reason,omitempty"`
	AppliedPeerCount  int    `json:"applied_peer_count"`
	ExitInstanceCount int    `json:"exit_instance_count"`
	ForwardingManaged bool   `json:"forwarding_managed"`
}

type OverlayRelayManager struct {
	cfg               *config.ServerConfig
	network           platform.NetworkManager
	privateKey        string
	device            relayDevice
	appliedPeers      []wg.PeerConfig
	forwardingManaged bool
}

type relayDevice interface {
	ApplyConfig(wg.Config) error
	Close() error
}

type ExitTunnelPool struct {
	cfg        *config.ServerConfig
	store      *Store
	runtimes   map[string]*ExitTunnelRuntime
	mode       string
	modeReason string
}

type ExitTunnelRuntime struct {
	ExitNodeID        string
	ExitNodeVirtualIP string
	AttachedClients   []ExitTunnelClient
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
		exitTunnels: &ExitTunnelPool{
			cfg:      cfg,
			store:    store,
			runtimes: make(map[string]*ExitTunnelRuntime),
			mode:     relayModeNormal,
		},
	}, nil
}

func (m *RelayManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return fmt.Errorf("relay manager is closed")
	}
	if removed, err := m.store.PruneExpiredNodes(); err != nil {
		return fmt.Errorf("prune expired nodes before relay start: %w", err)
	} else if removed > 0 {
		log.Printf("relay start pruned %d expired nodes before initial sync", removed)
	}
	if err := m.overlay.Start(ctx); err != nil {
		rollbackErr := m.rollbackStartLocked(ctx)
		if rollbackErr != nil {
			return fmt.Errorf("start overlay relay: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("start overlay relay: %w", err)
	}
	if err := m.syncLocked(ctx); err != nil {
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
	closeErr := m.overlay.Close()
	m.exitTunnels.ResetMode()
	return closeErr
}

func (m *RelayManager) Status() RelayStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RelayStatus{
		Mode:              m.exitTunnels.mode,
		Reason:            m.exitTunnels.modeReason,
		AppliedPeerCount:  len(m.overlay.appliedPeers),
		ExitInstanceCount: m.exitTunnels.runtimeCount(),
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
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil
	}
	plan, err := m.store.ExitTunnelPlanByExitNode(nodeID)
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
	ifName := formatExitTunnelInterfaceName("ett", exitTunnelIDSuffix(key, 12))
	hash := stableExitTunnelHash(key)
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
	firstErr := m.overlay.RollbackStart(ctx)
	m.exitTunnels.ResetMode()
	return firstErr
}

func (m *RelayManager) syncLocked(ctx context.Context) error {
	if err := m.exitTunnels.Sync(ctx, m.overlay); err != nil {
		return err
	}
	if m.exitTunnels.mode != relayModeNormal || m.exitTunnels.modeReason != "" {
		log.Printf("relay resumed normal mode: peers=%d", len(m.overlay.appliedPeers))
	}
	m.exitTunnels.setMode(relayModeNormal, "")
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
