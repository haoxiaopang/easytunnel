package model

import "time"

type NodeRole string

const (
	RoleClient   NodeRole = "client"
	RoleExitNode NodeRole = "exit"
)

type NodeStatus string

const (
	StatusRegistered NodeStatus = "registered"
	StatusHealthy    NodeStatus = "healthy"
	StatusUnhealthy  NodeStatus = "unhealthy"
	StatusStale      NodeStatus = "stale"
)

type Platform string

const (
	PlatformLinux   Platform = "linux"
	PlatformWindows Platform = "windows"
)

type Node struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	Platform           Platform   `json:"platform"`
	Role               NodeRole   `json:"role"`
	WireGuardPublicKey string     `json:"wireguard_public_key"`
	VirtualIP          string     `json:"virtual_ip"`
	Status             NodeStatus `json:"status"`
	CreatedAt          time.Time  `json:"created_at"`
	LastHeartbeatAt    time.Time  `json:"last_heartbeat_at"`
	LastConfigVersion  int64      `json:"last_config_version"`
	AdvertiseExitNode  bool       `json:"advertise_exit_node"`
}

type RegisterRequest struct {
	BootstrapToken     string   `json:"bootstrap_token"`
	NodeName           string   `json:"node_name"`
	Platform           Platform `json:"platform"`
	Role               NodeRole `json:"role"`
	WireGuardPublicKey string   `json:"wireguard_public_key"`
	AdvertiseExitNode  bool     `json:"advertise_exit_node"`
}

type RegisterResponse struct {
	NodeID          string `json:"node_id"`
	AuthToken       string `json:"auth_token"`
	VirtualIP       string `json:"virtual_ip"`
	RelayEndpoint   string `json:"relay_endpoint"`
	RelayVirtualIP  string `json:"relay_virtual_ip"`
	ConfigVersion   int64  `json:"config_version"`
	HeartbeatMillis int64  `json:"heartbeat_millis"`
}

type HeartbeatRequest struct {
	Status             string `json:"status"`
	LastConfigVersion  int64  `json:"last_config_version"`
	TunnelReady        bool   `json:"tunnel_ready"`
	UsingExitNode      bool   `json:"using_exit_node"`
	SelectedExitNodeID string `json:"selected_exit_node_id,omitempty"`
}

type HeartbeatResponse struct {
	Ack                 bool  `json:"ack"`
	ServerUnixSeconds   int64 `json:"server_unix_seconds"`
	NextHeartbeatMillis int64 `json:"next_heartbeat_millis"`
	ConfigVersion       int64 `json:"config_version"`
	ConfigChanged       bool  `json:"config_changed"`
}

type RelayInfo struct {
	Endpoint  string `json:"endpoint"`
	PublicKey string `json:"public_key,omitempty"`
	VirtualIP string `json:"virtual_ip"`
}

type PeerInfo struct {
	NodeID            string   `json:"node_id"`
	NodeName          string   `json:"node_name"`
	VirtualIP         string   `json:"virtual_ip"`
	Platform          Platform `json:"platform"`
	Role              NodeRole `json:"role"`
	AdvertiseExitNode bool     `json:"advertise_exit_node"`
}

type WireGuardPeerConfig struct {
	PublicKey           string   `json:"public_key"`
	Endpoint            string   `json:"endpoint,omitempty"`
	AllowedIPs          []string `json:"allowed_ips"`
	PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
}

type WireGuardConfig struct {
	InterfaceName string                `json:"interface_name,omitempty"`
	ListenPort    int                   `json:"listen_port,omitempty"`
	MTU           int                   `json:"mtu,omitempty"`
	Peers         []WireGuardPeerConfig `json:"peers"`
}

type ExitRelayAttachment struct {
	TunnelID            string   `json:"tunnel_id"`
	ExitNodeID          string   `json:"exit_node_id"`
	RelayEndpoint       string   `json:"relay_endpoint"`
	RelayPublicKey      string   `json:"relay_public_key"`
	AllowedIPs          []string `json:"allowed_ips"`
	PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
}

type HostedExitRelayAttachment struct {
	TunnelID            string   `json:"tunnel_id"`
	RelayEndpoint       string   `json:"relay_endpoint"`
	RelayPublicKey      string   `json:"relay_public_key"`
	AllowedIPs          []string `json:"allowed_ips,omitempty"`
	PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
}

type RouteSpec struct {
	CIDR      string `json:"cidr"`
	Via       string `json:"via"`
	KeepAlive bool   `json:"keep_alive,omitempty"`
}

type ConfigResponse struct {
	Version                int64                       `json:"version"`
	Self                   Node                        `json:"self"`
	Relay                  RelayInfo                   `json:"relay"`
	Peers                  []PeerInfo                  `json:"peers"`
	OverlayWireGuard       *WireGuardConfig            `json:"overlay_wireguard,omitempty"`
	SelectedExitAttachment *ExitRelayAttachment        `json:"selected_exit_attachment,omitempty"`
	HostedExitAttachments  []HostedExitRelayAttachment `json:"hosted_exit_attachments,omitempty"`
	WireGuard              *WireGuardConfig            `json:"wireguard,omitempty"`
	WireGuardPeers         []WireGuardPeerConfig       `json:"wireguard_peers,omitempty"`
	ExitNodes              []PeerInfo                  `json:"exit_nodes"`
	SelectedExitNodeID     string                      `json:"selected_exit_node_id,omitempty"`
	Routes                 []RouteSpec                 `json:"routes"`
	DNSMode                string                      `json:"dns_mode"`
	DNSServers             []string                    `json:"dns_servers,omitempty"`
}

type ExitNodeSelectionRequest struct {
	ExitNodeID string `json:"exit_node_id"`
	Enabled    bool   `json:"enabled"`
}

type ExitNodeSelectionResponse struct {
	SelectedExitNodeID string `json:"selected_exit_node_id,omitempty"`
	Enabled            bool   `json:"enabled"`
	ConfigVersion      int64  `json:"config_version"`
}
