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
	ExitNodeName      string
	ExitNodeVirtualIP string
	ExitNodePublicKey string
	AttachedClients   []ExitRelayClient
	InterfaceName     string
	ListenPort        int
	PrivateKeyPath    string
	PrivateKey        string
	PublicKey         string
	Device            *wg.Device
	AppliedPeers      []wg.PeerConfig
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
		AppliedRouteCount: len(m.exitPool.appliedExitRoutes),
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
	if m.exitPool.useSingleExitCompatibilityPath() {
		snapshot.SelectedExitAttachment = nil
		snapshot.HostedExitAttachments = nil
		return nil
	}
	attachment, err := m.selectedExitAttachmentLocked(nodeID)
	if err != nil {
		return err
	}
	snapshot.SelectedExitAttachment = attachment
	hosted, err := m.hostedExitAttachmentsLocked(snapshot.Self.ID)
	if err != nil {
		return err
	}
	snapshot.HostedExitAttachments = hosted
	return nil
}

func (m *RelayManager) selectedExitAttachmentLocked(nodeID string) (*model.ExitRelayAttachment, error) {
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
	instance, ok := m.exitPool.instances[selectedExitNodeID]
	if !ok || instance == nil || instance.Device == nil || instance.PublicKey == "" || instance.ListenPort == 0 {
		return nil, nil
	}
	endpoint, err := replaceEndpointPort(m.cfg.RelayEndpoint, instance.ListenPort)
	if err != nil {
		return nil, err
	}
	return &model.ExitRelayAttachment{
		TunnelID:            instance.ExitNodeID,
		ExitNodeID:          instance.ExitNodeID,
		RelayEndpoint:       endpoint,
		RelayPublicKey:      instance.PublicKey,
		AllowedIPs:          []string{"0.0.0.0/1", "128.0.0.0/1"},
		PersistentKeepalive: 25,
	}, nil
}

func (m *RelayManager) hostedExitAttachmentsLocked(nodeID string) ([]model.HostedExitRelayAttachment, error) {
	if m.exitPool.useSingleExitCompatibilityPath() {
		return nil, nil
	}
	if strings.TrimSpace(nodeID) == "" {
		return nil, nil
	}
	instance, ok := m.exitPool.instances[nodeID]
	if !ok || instance == nil || instance.Device == nil || instance.PublicKey == "" || instance.ListenPort == 0 {
		return nil, nil
	}
	endpoint, err := replaceEndpointPort(m.cfg.RelayEndpoint, instance.ListenPort)
	if err != nil {
		return nil, err
	}
	allowedIPs := make([]string, 0, len(instance.AttachedClients))
	for _, client := range instance.AttachedClients {
		if strings.TrimSpace(client.VirtualIP) == "" {
			continue
		}
		allowedIPs = append(allowedIPs, client.VirtualIP+"/32")
	}
	return []model.HostedExitRelayAttachment{{
		TunnelID:            instance.ExitNodeID,
		RelayEndpoint:       endpoint,
		RelayPublicKey:      instance.PublicKey,
		AllowedIPs:          allowedIPs,
		PersistentKeepalive: 25,
	}}, nil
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
		log.Printf("relay resumed normal mode: peers=%d exit-routes=%d", len(m.overlay.appliedPeers), len(m.exitPool.appliedExitRoutes))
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
