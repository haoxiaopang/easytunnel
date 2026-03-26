package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"easytunnel/internal/model"
	"easytunnel/internal/route"
)

type LocalState struct {
	NodeID                    string                        `json:"node_id"`
	AuthToken                 string                        `json:"auth_token"`
	VirtualIP                 string                        `json:"virtual_ip"`
	RegisteredNodeName        string                        `json:"registered_node_name,omitempty"`
	RegisteredRole            string                        `json:"registered_role,omitempty"`
	RegisteredPlatform        string                        `json:"registered_platform,omitempty"`
	RegisteredAdvertiseExit   bool                          `json:"registered_advertise_exit,omitempty"`
	LastReceivedConfigVersion int64                         `json:"last_received_config_version,omitempty"`
	LastAppliedConfigVersion  int64                         `json:"last_applied_config_version"`
	SelectedExitNodeID        string                        `json:"selected_exit_node_id,omitempty"`
	PrivateKeyPath            string                        `json:"private_key_path,omitempty"`
	LastReceivedConfig        *model.ConfigResponse         `json:"last_received_config,omitempty"`
	DNSSnapshot               *PersistedDNSConfig           `json:"dns_snapshot,omitempty"`
	RouteSnapshot             *route.PersistedSnapshot      `json:"route_snapshot,omitempty"`
	ExitServiceSnapshot       *PersistedExitServiceSnapshot `json:"exit_service_snapshot,omitempty"`
}

type PersistedDNSConfig struct {
	Mode    string   `json:"mode,omitempty"`
	Servers []string `json:"servers,omitempty"`
}

type PersistedExitServiceSnapshot struct {
	ForwardRuleConfigs        []PersistedForwardRuleConfig `json:"forward_rule_configs,omitempty"`
	SelectedExitTunnelConfigs []PersistedIPTunnelConfig    `json:"selected_exit_tunnel_configs,omitempty"`
	HostedExitTunnelConfigs   []PersistedIPTunnelConfig    `json:"hosted_exit_tunnel_configs,omitempty"`
	ExitTunnelConfigs         []PersistedIPTunnelConfig    `json:"exit_tunnel_configs,omitempty"`
	NATConfigs                []PersistedNATConfig         `json:"nat_configs,omitempty"`
	ForwardingManaged         bool                         `json:"forwarding_managed,omitempty"`
}

type PersistedForwardRuleConfig struct {
	Enabled    bool   `json:"enabled,omitempty"`
	Inbound    string `json:"inbound,omitempty"`
	Outbound   string `json:"outbound,omitempty"`
	SourceCIDR string `json:"source_cidr,omitempty"`
}

type PersistedIPTunnelConfig struct {
	Name        string `json:"name,omitempty"`
	Local       string `json:"local,omitempty"`
	Remote      string `json:"remote,omitempty"`
	AddressCIDR string `json:"address_cidr,omitempty"`
}

type PersistedNATConfig struct {
	Enabled    bool   `json:"enabled,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Outbound   string `json:"outbound,omitempty"`
	SourceCIDR string `json:"source_cidr,omitempty"`
	ToSource   string `json:"to_source,omitempty"`
}

type Store struct {
	path string
	mu   sync.Mutex
}

func New(path string) *Store {
	return &Store{path: path}
}

func (s *Store) Load() (*LocalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return &LocalState{}, nil
		}
		return nil, fmt.Errorf("read state: %w", err)
	}

	var local LocalState
	if err := json.Unmarshal(data, &local); err != nil {
		return nil, fmt.Errorf("parse state: %w", err)
	}
	return &local, nil
}

func (s *Store) Save(local *LocalState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil && filepath.Dir(s.path) != "." {
		return fmt.Errorf("create state dir: %w", err)
	}

	data, err := json.MarshalIndent(local, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}

	if err := os.WriteFile(s.path, data, 0o600); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}
