package wg

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

type Config struct {
	InterfaceName string
	PrivateKey    string
	ListenPort    int
	MTU           int
	Peers         []PeerConfig
}

type PeerConfig struct {
	PublicKey           string
	Endpoint            string
	AllowedIPs          []string
	PersistentKeepalive int
}

type Device struct {
	name   string
	tunDev tun.Device
	dev    *device.Device
}

func New(cfg Config) (*Device, error) {
	mtu := cfg.MTU
	if mtu == 0 {
		mtu = device.DefaultMTU
	}

	tunDev, err := tun.CreateTUN(cfg.InterfaceName, mtu)
	if err != nil {
		return nil, fmt.Errorf("create tun %q: %w", cfg.InterfaceName, err)
	}

	logger := device.NewLogger(device.LogLevelSilent, "easytunnel: ")
	dev := device.NewDevice(tunDev, conn.NewDefaultBind(), logger)

	wrapped := &Device{name: cfg.InterfaceName, tunDev: tunDev, dev: dev}
	if err := wrapped.ApplyConfig(cfg); err != nil {
		_ = wrapped.Close()
		return nil, err
	}

	return wrapped, nil
}

func (d *Device) Close() error {
	if d.dev != nil {
		d.dev.Close()
	}
	if d.tunDev != nil {
		return d.tunDev.Close()
	}
	return nil
}

func (d *Device) InterfaceName() string {
	return d.name
}

func (d *Device) ApplyConfig(cfg Config) error {
	if d.dev == nil {
		return fmt.Errorf("wireguard device is not initialized")
	}
	configText, err := buildUAPIConfig(cfg)
	if err != nil {
		return err
	}
	if err := d.dev.IpcSet(configText); err != nil {
		return fmt.Errorf("configure wireguard device: %w", err)
	}
	if err := d.dev.Up(); err != nil {
		return fmt.Errorf("bring wireguard device up: %w", err)
	}
	return nil
}

func buildUAPIConfig(cfg Config) (string, error) {
	privateHex, err := base64ToHex(cfg.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("decode private key: %w", err)
	}

	var builder strings.Builder
	builder.WriteString("private_key=")
	builder.WriteString(privateHex)
	builder.WriteString("\nreplace_peers=true\n")
	if cfg.ListenPort > 0 {
		builder.WriteString(fmt.Sprintf("listen_port=%d\n", cfg.ListenPort))
	}

	for _, peer := range cfg.Peers {
		publicHex, err := base64ToHex(peer.PublicKey)
		if err != nil {
			return "", fmt.Errorf("decode peer public key: %w", err)
		}
		builder.WriteString("public_key=")
		builder.WriteString(publicHex)
		builder.WriteString("\n")
		if peer.Endpoint != "" {
			builder.WriteString("endpoint=")
			builder.WriteString(peer.Endpoint)
			builder.WriteString("\n")
		}
		builder.WriteString("replace_allowed_ips=true\n")
		for _, allowedIP := range peer.AllowedIPs {
			builder.WriteString("allowed_ip=")
			builder.WriteString(allowedIP)
			builder.WriteString("\n")
		}
		if peer.PersistentKeepalive > 0 {
			builder.WriteString(fmt.Sprintf("persistent_keepalive_interval=%d\n", peer.PersistentKeepalive))
		}
	}

	return builder.String(), nil
}

func base64ToHex(value string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
