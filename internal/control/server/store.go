package server

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
)

var (
	ErrInvalidBootstrapToken   = errors.New("invalid bootstrap token")
	ErrNodeAlreadyExists       = errors.New("node already exists")
	ErrInvalidRole             = errors.New("invalid node role")
	ErrInvalidPlatform         = errors.New("invalid platform")
	ErrUnsupportedPlatformRole = errors.New("unsupported platform and role combination")
	ErrExitNodeNotFound        = errors.New("selected exit node not found")
)

type Store struct {
	db             *sql.DB
	cfg            *config.ServerConfig
	network        *net.IPNet
	relayVirtualIP string
}

type RelayPeer struct {
	NodeID             string
	WireGuardPublicKey string
	VirtualIP          string
	AllowedIPs         []string
}

type ExitTunnelClient struct {
	NodeID             string
	NodeName           string
	VirtualIP          string
	WireGuardPublicKey string
}

type ExitTunnelPlan struct {
	ExitNodeID        string
	ExitNodeName      string
	ExitNodeVirtualIP string
	ExitNodePublicKey string
	AttachedClients   []ExitTunnelClient
}

func OpenStore(cfg *config.ServerConfig) (*Store, error) {
	db, err := sql.Open("sqlite", cfg.DatabasePath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set sqlite busy timeout: %w", err)
	}

	_, network, err := net.ParseCIDR(cfg.NetworkCIDR)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("parse network cidr: %w", err)
	}

	store := &Store{db: db, cfg: cfg, network: network, relayVirtualIP: cfg.RelayVirtualIP}
	if err := store.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.seedBootstrapTokens(cfg.BootstrapTokens); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) initSchema() error {
	const schema = `
CREATE TABLE IF NOT EXISTS nodes (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
	bootstrap_token TEXT NOT NULL DEFAULT '',
  platform TEXT NOT NULL,
  role TEXT NOT NULL,
  wg_public_key TEXT NOT NULL,
  virtual_ip TEXT NOT NULL UNIQUE,
  status TEXT NOT NULL,
  advertise_exit_node INTEGER NOT NULL DEFAULT 0,
  auth_token TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  last_heartbeat_at INTEGER NOT NULL,
  last_config_version INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS bootstrap_tokens (
  token TEXT PRIMARY KEY,
  consumed INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS exit_node_selections (
  client_node_id TEXT PRIMARY KEY,
  exit_node_id TEXT,
  enabled INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  FOREIGN KEY(client_node_id) REFERENCES nodes(id),
  FOREIGN KEY(exit_node_id) REFERENCES nodes(id)
);

CREATE TABLE IF NOT EXISTS metadata (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`

	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE nodes ADD COLUMN bootstrap_token TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
		return fmt.Errorf("migrate nodes.bootstrap_token: %w", err)
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO metadata(key, value) VALUES ('config_version', '1')`); err != nil {
		return fmt.Errorf("init metadata: %w", err)
	}
	return nil
}

func (s *Store) seedBootstrapTokens(tokens []string) error {
	for _, token := range tokens {
		if token == "" {
			continue
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO bootstrap_tokens(token, consumed, created_at) VALUES (?, 0, ?)`, token, time.Now().Unix()); err != nil {
			return fmt.Errorf("seed bootstrap token: %w", err)
		}
	}
	return nil
}

func (s *Store) RegisterNode(req model.RegisterRequest) (*model.RegisterResponse, error) {
	if req.Role != model.RoleClient && req.Role != model.RoleExitNode {
		return nil, ErrInvalidRole
	}
	if req.Platform != model.PlatformLinux && req.Platform != model.PlatformWindows && req.Platform != model.PlatformAndroid {
		return nil, ErrInvalidPlatform
	}
	if (req.Platform == model.PlatformWindows || req.Platform == model.PlatformAndroid) && (req.Role == model.RoleExitNode || req.AdvertiseExitNode) {
		return nil, ErrUnsupportedPlatformRole
	}
	if req.NodeName == "" || req.WireGuardPublicKey == "" {
		return nil, fmt.Errorf("node_name and wireguard_public_key are required")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := s.pruneExpiredNodesTx(tx, time.Now().Add(-s.cfg.HeartbeatTimeout).Unix()); err != nil {
		return nil, err
	}

	var consumed int
	err = tx.QueryRow(`SELECT consumed FROM bootstrap_tokens WHERE token = ?`, req.BootstrapToken).Scan(&consumed)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidBootstrapToken
		}
		return nil, err
	}
	if consumed != 0 {
		return nil, ErrInvalidBootstrapToken
	}

	var existing string
	err = tx.QueryRow(`SELECT id FROM nodes WHERE name = ?`, req.NodeName).Scan(&existing)
	if err == nil {
		return nil, ErrNodeAlreadyExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	virtualIP, err := s.allocateVirtualIP(tx)
	if err != nil {
		return nil, err
	}
	nodeID, err := randomToken(18)
	if err != nil {
		return nil, err
	}
	authToken, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	configVersion, err := s.bumpConfigVersion(tx)
	if err != nil {
		return nil, err
	}

	_, err = tx.Exec(`
INSERT INTO nodes(id, name, bootstrap_token, platform, role, wg_public_key, virtual_ip, status, advertise_exit_node, auth_token, created_at, last_heartbeat_at, last_config_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`, nodeID, req.NodeName, req.BootstrapToken, string(req.Platform), string(req.Role), req.WireGuardPublicKey, virtualIP, string(model.StatusRegistered), boolToInt(req.AdvertiseExitNode), authToken, now, now, configVersion)
	if err != nil {
		return nil, err
	}

	if _, err := tx.Exec(`UPDATE bootstrap_tokens SET consumed = 1 WHERE token = ?`, req.BootstrapToken); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &model.RegisterResponse{
		NodeID:         nodeID,
		AuthToken:      authToken,
		VirtualIP:      virtualIP,
		RelayEndpoint:  s.cfg.RelayEndpoint,
		RelayVirtualIP: s.cfg.RelayVirtualIP,
		ConfigVersion:  configVersion,
	}, nil
}

func (s *Store) UnregisterNode(nodeID string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	removed, err := s.deleteNodeTx(tx, nodeID)
	if err != nil || !removed {
		return removed, err
	}
	if _, err := s.bumpConfigVersion(tx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) PruneExpiredNodes() (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	removed, err := s.pruneExpiredNodesTx(tx, time.Now().Add(-s.cfg.HeartbeatTimeout).Unix())
	if err != nil {
		return 0, err
	}
	if removed == 0 {
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if _, err := s.bumpConfigVersion(tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return removed, nil
}

func (s *Store) AuthenticateNode(nodeID, token string) (bool, error) {
	var stored string
	err := s.db.QueryRow(`SELECT auth_token FROM nodes WHERE id = ?`, nodeID).Scan(&stored)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return stored == token, nil
}

func (s *Store) UpdateHeartbeat(nodeID string, req model.HeartbeatRequest) (*model.HeartbeatResponse, error) {
	currentVersion, err := s.currentConfigVersion()
	if err != nil {
		return nil, err
	}

	_, err = s.db.Exec(`UPDATE nodes SET status = ?, last_heartbeat_at = ?, last_config_version = ? WHERE id = ?`, req.Status, time.Now().Unix(), req.LastConfigVersion, nodeID)
	if err != nil {
		return nil, err
	}

	return &model.HeartbeatResponse{
		Ack:               true,
		ServerUnixSeconds: time.Now().Unix(),
		ConfigVersion:     currentVersion,
		ConfigChanged:     currentVersion > req.LastConfigVersion,
	}, nil
}

func (s *Store) CurrentConfig(nodeID string, currentVersion int64) (*model.ConfigResponse, bool, error) {
	if err := s.normalizeInvalidExitSelections(); err != nil {
		return nil, false, err
	}
	version, err := s.currentConfigVersion()
	if err != nil {
		return nil, false, err
	}
	if version == currentVersion {
		return nil, false, nil
	}

	self, err := s.getNode(nodeID)
	if err != nil {
		return nil, false, err
	}

	peers, err := s.listPeers(nodeID)
	if err != nil {
		return nil, false, err
	}
	exitNodes := make([]model.PeerInfo, 0)
	for _, peer := range peers {
		if peer.AdvertiseExitNode && peer.Platform == model.PlatformLinux {
			exitNodes = append(exitNodes, peer)
		}
	}

	selectedExit, enabled, err := s.selectedExitNode(nodeID)
	if err != nil {
		return nil, false, err
	}
	routes := []model.RouteSpec{{CIDR: s.cfg.NetworkCIDR, Via: "relay"}}
	if enabled && selectedExit != "" {
		routes = append(routes,
			model.RouteSpec{CIDR: hostCIDRFromEndpoint(s.cfg.RelayEndpoint), Via: "physical", KeepAlive: true},
			model.RouteSpec{CIDR: "0.0.0.0/0", Via: "selected-exit"},
		)
	}
	overlayWGConfig := s.buildConfigWireGuardConfig(routes)
	var wgPeers []model.WireGuardPeerConfig
	if overlayWGConfig != nil {
		wgPeers = append(wgPeers, overlayWGConfig.Peers...)
	}

	return &model.ConfigResponse{
		Version: version,
		Self:    *self,
		Relay: model.RelayInfo{
			Endpoint:  s.cfg.RelayEndpoint,
			PublicKey: s.cfg.RelayPublicKey,
			VirtualIP: s.cfg.RelayVirtualIP,
		},
		Peers:              peers,
		OverlayWireGuard:   overlayWGConfig,
		SelectedExitTunnel: nil,
		HostedExitTunnels:  nil,
		WireGuard:          overlayWGConfig,
		WireGuardPeers:     wgPeers,
		ExitNodes:          exitNodes,
		SelectedExitNodeID: selectedExit,
		Routes:             routes,
		DNSMode:            "local",
	}, true, nil
}

func (s *Store) buildConfigWireGuardConfig(routes []model.RouteSpec) *model.WireGuardConfig {
	if s.cfg.RelayPublicKey == "" {
		return nil
	}
	allowedIPs := make([]string, 0, len(routes))
	for _, route := range routes {
		if route.Via != "relay" {
			continue
		}
		allowedIPs = append(allowedIPs, route.CIDR)
	}
	if len(allowedIPs) == 0 {
		allowedIPs = append(allowedIPs, s.cfg.NetworkCIDR)
	}
	return &model.WireGuardConfig{
		InterfaceName: "easytunnel0",
		Peers: []model.WireGuardPeerConfig{{
			PublicKey:           s.cfg.RelayPublicKey,
			Endpoint:            s.cfg.RelayEndpoint,
			AllowedIPs:          allowedIPs,
			PersistentKeepalive: 25,
		}},
	}
}

func (s *Store) SetExitNode(nodeID string, req model.ExitNodeSelectionRequest) (*model.ExitNodeSelectionResponse, error) {
	if !req.Enabled || req.ExitNodeID == "" {
		version, err := s.upsertExitSelection(nodeID, "", false)
		if err != nil {
			return nil, err
		}
		return &model.ExitNodeSelectionResponse{Enabled: false, ConfigVersion: version}, nil
	}

	exitNode, err := s.getNode(req.ExitNodeID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrExitNodeNotFound
		}
		return nil, err
	}
	if exitNode.Platform != model.PlatformLinux || !exitNode.AdvertiseExitNode {
		return nil, ErrExitNodeNotFound
	}

	version, err := s.upsertExitSelection(nodeID, req.ExitNodeID, true)
	if err != nil {
		return nil, err
	}
	return &model.ExitNodeSelectionResponse{SelectedExitNodeID: req.ExitNodeID, Enabled: true, ConfigVersion: version}, nil
}

func (s *Store) RelayBasePeers() ([]RelayPeer, error) {
	return s.relayPeers()
}

func (s *Store) relayPeers() ([]RelayPeer, error) {
	rows, err := s.db.Query(`
SELECT id, wg_public_key, virtual_ip
FROM nodes
ORDER BY name ASC
`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	peers := make([]RelayPeer, 0)
	for rows.Next() {
		var peer RelayPeer
		if err := rows.Scan(&peer.NodeID, &peer.WireGuardPublicKey, &peer.VirtualIP); err != nil {
			return nil, err
		}
		peer.AllowedIPs = []string{peer.VirtualIP + "/32"}
		peers = append(peers, peer)
	}
	return peers, rows.Err()
}

func (s *Store) ExitTunnelPlans() ([]ExitTunnelPlan, error) {
	rows, err := s.db.Query(`
SELECT e.id, e.name, e.virtual_ip, e.wg_public_key,
	c.id, c.name, c.virtual_ip, c.wg_public_key
FROM exit_node_selections sel
JOIN nodes c ON c.id = sel.client_node_id
JOIN nodes e ON e.id = sel.exit_node_id
WHERE sel.enabled = 1 AND sel.exit_node_id IS NOT NULL AND sel.exit_node_id != ''
  AND e.role = ? AND e.platform = ? AND e.advertise_exit_node = 1
ORDER BY e.name ASC, c.name ASC
`, string(model.RoleExitNode), string(model.PlatformLinux))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	plans := make([]ExitTunnelPlan, 0)
	indexByExitNodeID := make(map[string]int)
	for rows.Next() {
		var (
			exitNodeID        string
			exitNodeName      string
			exitNodeVirtualIP string
			exitNodePublicKey string
			clientNodeID      string
			clientNodeName    string
			clientVirtualIP   string
			clientPublicKey   string
		)
		if err := rows.Scan(&exitNodeID, &exitNodeName, &exitNodeVirtualIP, &exitNodePublicKey, &clientNodeID, &clientNodeName, &clientVirtualIP, &clientPublicKey); err != nil {
			return nil, err
		}
		index, ok := indexByExitNodeID[exitNodeID]
		if !ok {
			plans = append(plans, ExitTunnelPlan{
				ExitNodeID:        exitNodeID,
				ExitNodeName:      exitNodeName,
				ExitNodeVirtualIP: exitNodeVirtualIP,
				ExitNodePublicKey: exitNodePublicKey,
			})
			index = len(plans) - 1
			indexByExitNodeID[exitNodeID] = index
		}
		plans[index].AttachedClients = append(plans[index].AttachedClients, ExitTunnelClient{
			NodeID:             clientNodeID,
			NodeName:           clientNodeName,
			VirtualIP:          clientVirtualIP,
			WireGuardPublicKey: clientPublicKey,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return plans, nil
}

func (s *Store) ExitTunnelPlanByExitNode(exitNodeID string) (*ExitTunnelPlan, error) {
	plans, err := s.ExitTunnelPlans()
	if err != nil {
		return nil, err
	}
	for _, plan := range plans {
		if plan.ExitNodeID == exitNodeID {
			copyPlan := plan
			copyPlan.AttachedClients = append([]ExitTunnelClient(nil), plan.AttachedClients...)
			return &copyPlan, nil
		}
	}
	return nil, nil
}

func (s *Store) getNode(nodeID string) (*model.Node, error) {
	var node model.Node
	var platform, role, status string
	var advertise int
	var createdAt, lastHeartbeat int64
	err := s.db.QueryRow(`
SELECT id, name, platform, role, wg_public_key, virtual_ip, status, advertise_exit_node, created_at, last_heartbeat_at, last_config_version
FROM nodes WHERE id = ?
`, nodeID).Scan(&node.ID, &node.Name, &platform, &role, &node.WireGuardPublicKey, &node.VirtualIP, &status, &advertise, &createdAt, &lastHeartbeat, &node.LastConfigVersion)
	if err != nil {
		return nil, err
	}
	node.Platform = model.Platform(platform)
	node.Role = model.NodeRole(role)
	node.Status = model.NodeStatus(status)
	node.AdvertiseExitNode = advertise == 1
	node.CreatedAt = time.Unix(createdAt, 0)
	node.LastHeartbeatAt = time.Unix(lastHeartbeat, 0)
	return &node, nil
}

func (s *Store) listPeers(nodeID string) ([]model.PeerInfo, error) {
	rows, err := s.db.Query(`
SELECT id, name, virtual_ip, platform, role, advertise_exit_node
FROM nodes WHERE id != ? ORDER BY name ASC
`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var peers []model.PeerInfo
	for rows.Next() {
		var peer model.PeerInfo
		var platform, role string
		var advertise int
		if err := rows.Scan(&peer.NodeID, &peer.NodeName, &peer.VirtualIP, &platform, &role, &advertise); err != nil {
			return nil, err
		}
		peer.Platform = model.Platform(platform)
		peer.Role = model.NodeRole(role)
		peer.AdvertiseExitNode = advertise == 1
		peers = append(peers, peer)
	}
	return peers, rows.Err()
}

func (s *Store) selectedExitNode(nodeID string) (string, bool, error) {
	var exitID sql.NullString
	var enabled int
	err := s.db.QueryRow(`
SELECT sel.exit_node_id, sel.enabled
FROM exit_node_selections sel
LEFT JOIN nodes e ON e.id = sel.exit_node_id
WHERE sel.client_node_id = ?
  AND (
    sel.enabled = 0
    OR sel.exit_node_id IS NULL
    OR sel.exit_node_id = ''
    OR (e.role = ? AND e.platform = ? AND e.advertise_exit_node = 1)
  )
`, nodeID, string(model.RoleExitNode), string(model.PlatformLinux)).Scan(&exitID, &enabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return exitID.String, enabled == 1, nil
}

func (s *Store) upsertExitSelection(nodeID, exitNodeID string, enabled bool) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	version, err := s.bumpConfigVersion(tx)
	if err != nil {
		return 0, err
	}

	_, err = tx.Exec(`
INSERT INTO exit_node_selections(client_node_id, exit_node_id, enabled, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(client_node_id) DO UPDATE SET exit_node_id = excluded.exit_node_id, enabled = excluded.enabled, updated_at = excluded.updated_at
`, nodeID, nullIfEmpty(exitNodeID), boolToInt(enabled), time.Now().Unix())
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return version, nil
}

func (s *Store) normalizeInvalidExitSelections() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	result, err := tx.Exec(`
UPDATE exit_node_selections AS sel
SET exit_node_id = NULL,
    enabled = 0,
    updated_at = ?
WHERE sel.exit_node_id IS NOT NULL
  AND sel.exit_node_id != ''
  AND NOT EXISTS (
    SELECT 1
    FROM nodes e
    WHERE e.id = sel.exit_node_id
      AND e.role = ?
      AND e.platform = ?
      AND e.advertise_exit_node = 1
  )
`, time.Now().Unix(), string(model.RoleExitNode), string(model.PlatformLinux))
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return tx.Commit()
	}

	if _, err := s.bumpConfigVersion(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) allocateVirtualIP(tx *sql.Tx) (string, error) {
	used := map[string]struct{}{s.relayVirtualIP: {}}
	rows, err := tx.Query(`SELECT virtual_ip FROM nodes`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return "", err
		}
		used[ip] = struct{}{}
	}

	base := append(net.IP(nil), s.network.IP.To4()...)
	if base == nil {
		return "", fmt.Errorf("only IPv4 networks are supported in phase 1")
	}
	for host := 10; host < 255; host++ {
		candidate := append(net.IP(nil), base...)
		candidate[3] = byte(host)
		ip := candidate.String()
		if _, exists := used[ip]; !exists {
			return ip, nil
		}
	}
	return "", fmt.Errorf("no free virtual IP addresses left in %s", s.cfg.NetworkCIDR)
}

func (s *Store) currentConfigVersion() (int64, error) {
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM metadata WHERE key = 'config_version'`).Scan(&raw); err != nil {
		return 0, err
	}
	var version int64
	_, err := fmt.Sscan(raw, &version)
	if err != nil {
		return 0, err
	}
	return version, nil
}

func (s *Store) bumpConfigVersion(tx *sql.Tx) (int64, error) {
	var raw string
	if err := tx.QueryRow(`SELECT value FROM metadata WHERE key = 'config_version'`).Scan(&raw); err != nil {
		return 0, err
	}
	var version int64
	if _, err := fmt.Sscan(raw, &version); err != nil {
		return 0, err
	}
	version++
	if _, err := tx.Exec(`UPDATE metadata SET value = ? WHERE key = 'config_version'`, fmt.Sprintf("%d", version)); err != nil {
		return 0, err
	}
	return version, nil
}

func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func hostCIDRFromEndpoint(endpoint string) string {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return endpoint
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return endpoint
	}
	if ip.To4() != nil {
		return fmt.Sprintf("%s/32", ip.String())
	}
	return fmt.Sprintf("%s/128", ip.String())
}

func (s *Store) pruneExpiredNodesTx(tx *sql.Tx, staleBefore int64) (int, error) {
	rows, err := tx.Query(`SELECT id FROM nodes WHERE last_heartbeat_at < ?`, staleBefore)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var nodeIDs []string
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			return 0, err
		}
		nodeIDs = append(nodeIDs, nodeID)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	removed := 0
	for _, nodeID := range nodeIDs {
		deleted, err := s.deleteNodeTx(tx, nodeID)
		if err != nil {
			return removed, err
		}
		if deleted {
			removed++
		}
	}
	return removed, nil
}

func (s *Store) deleteNodeTx(tx *sql.Tx, nodeID string) (bool, error) {
	var bootstrapToken string
	err := tx.QueryRow(`SELECT bootstrap_token FROM nodes WHERE id = ?`, nodeID).Scan(&bootstrapToken)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM exit_node_selections WHERE client_node_id = ? OR exit_node_id = ?`, nodeID, nodeID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM nodes WHERE id = ?`, nodeID); err != nil {
		return false, err
	}
	if bootstrapToken != "" {
		if _, err := tx.Exec(`UPDATE bootstrap_tokens SET consumed = 0 WHERE token = ?`, bootstrapToken); err != nil {
			return false, err
		}
	}
	return true, nil
}
