package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

type ServerConfig struct {
	ListenAddress       string        `yaml:"listen_address"`
	DatabasePath        string        `yaml:"database_path"`
	NetworkCIDR         string        `yaml:"network_cidr"`
	RelayInterfaceName  string        `yaml:"relay_interface_name"`
	RelayEndpoint       string        `yaml:"relay_endpoint"`
	RelayPublicKey      string        `yaml:"relay_public_key"`
	RelayPrivateKeyPath string        `yaml:"relay_private_key_path"`
	RelayVirtualIP      string        `yaml:"relay_virtual_ip"`
	BootstrapTokens     []string      `yaml:"bootstrap_tokens"`
	HeartbeatInterval   time.Duration `yaml:"heartbeat_interval"`
	HeartbeatTimeout    time.Duration `yaml:"heartbeat_timeout"`
	ControlPlaneDomain  string        `yaml:"control_plane_domain"`
}

type ClientConfig struct {
	ControlURL        string `yaml:"control_url"`
	NodeName          string `yaml:"node_name"`
	Platform          string `yaml:"platform"`
	Role              string `yaml:"role"`
	StatePath         string `yaml:"state_path"`
	PrivateKeyPath    string `yaml:"private_key_path"`
	BootstrapToken    string `yaml:"bootstrap_token"`
	PreferredExitNode string `yaml:"preferred_exit_node"`
	DNSMode           string `yaml:"dns_mode"`
}

func LoadServerConfig(path string) (*ServerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read server config: %w", err)
	}

	var cfg ServerConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse server config: %w", err)
	}

	if cfg.ListenAddress == "" {
		cfg.ListenAddress = ":8443"
	}
	if cfg.DatabasePath == "" {
		cfg.DatabasePath = filepath.Clean("easytunnel.db")
	}
	if cfg.NetworkCIDR == "" {
		cfg.NetworkCIDR = "10.10.0.0/24"
	}
	if cfg.RelayInterfaceName == "" {
		cfg.RelayInterfaceName = filepath.Clean("easytunnel-relay0")
	}
	if cfg.RelayVirtualIP == "" {
		cfg.RelayVirtualIP = "10.10.0.1"
	}
	if cfg.RelayPrivateKeyPath == "" {
		cfg.RelayPrivateKeyPath = filepath.Clean("easytunnel-relay.key")
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 30 * time.Second
	}
	if cfg.HeartbeatTimeout == 0 {
		cfg.HeartbeatTimeout = 35 * time.Second
	}

	if _, _, err := net.ParseCIDR(cfg.NetworkCIDR); err != nil {
		return nil, fmt.Errorf("invalid network_cidr: %w", err)
	}
	if net.ParseIP(cfg.RelayVirtualIP) == nil {
		return nil, fmt.Errorf("invalid relay_virtual_ip %q", cfg.RelayVirtualIP)
	}
	if cfg.RelayEndpoint == "" {
		return nil, fmt.Errorf("relay_endpoint is required")
	}

	return &cfg, nil
}

func LoadClientConfig(path string) (*ClientConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read client config: %w", err)
	}

	var cfg ClientConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse client config: %w", err)
	}

	if cfg.ControlURL == "" {
		return nil, fmt.Errorf("control_url is required")
	}
	if cfg.NodeName == "" {
		return nil, fmt.Errorf("node_name is required")
	}
	if cfg.Platform == "" {
		cfg.Platform = "linux"
	}
	if cfg.Role == "" {
		cfg.Role = "client"
	}
	if cfg.StatePath == "" {
		cfg.StatePath = filepath.Clean("easytunnel-state.json")
	}
	if cfg.DNSMode == "" {
		cfg.DNSMode = "local"
	}

	return &cfg, nil
}
