//go:build linux

package server

import (
	"context"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"strings"

	"easytunnel/internal/wg"
	"easytunnel/internal/wgkey"

	"github.com/vishvananda/netlink"
)

func (i *ExitRelayInstance) PrepareRuntime() error {
	if i == nil {
		return nil
	}
	if strings.TrimSpace(i.PrivateKeyPath) == "" {
		return fmt.Errorf("exit relay private key path is empty")
	}
	privateKey, err := wgkey.EnsurePrivateKey(i.PrivateKeyPath)
	if err != nil {
		return fmt.Errorf("ensure exit relay private key: %w", err)
	}
	publicKey, err := wgkey.PublicFromPrivate(privateKey)
	if err != nil {
		return fmt.Errorf("derive exit relay public key: %w", err)
	}
	i.PrivateKey = privateKey
	i.PublicKey = publicKey
	if i.Phase == "" || i.Phase == "planned" {
		i.Phase = "runtime-prepared"
	}
	return nil
}

func (i *ExitRelayInstance) EnsureDevice(ctx context.Context) error {
	if i == nil {
		return nil
	}
	if err := i.PrepareRuntime(); err != nil {
		return err
	}
	desiredPeers, err := i.desiredPeers()
	if err != nil {
		return err
	}
	if i.Device == nil {
		device, err := wg.New(wg.Config{
			InterfaceName: i.InterfaceName,
			PrivateKey:    i.PrivateKey,
			ListenPort:    i.ListenPort,
			Peers:         desiredPeers,
		})
		if err != nil {
			return fmt.Errorf("create exit relay device %s: %w", i.InterfaceName, err)
		}
		i.Device = device
	} else {
		if err := i.Device.ApplyConfig(wg.Config{
			InterfaceName: i.InterfaceName,
			PrivateKey:    i.PrivateKey,
			ListenPort:    i.ListenPort,
			Peers:         desiredPeers,
		}); err != nil {
			return fmt.Errorf("apply exit relay config %s: %w", i.InterfaceName, err)
		}
	}
	link, err := netlink.LinkByName(i.InterfaceName)
	if err != nil {
		return fmt.Errorf("lookup exit relay interface %s: %w", i.InterfaceName, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("set exit relay interface up %s: %w", i.InterfaceName, err)
	}
	i.AppliedPeers = clonePeerConfigs(desiredPeers)
	i.Phase = "device-ready"
	_ = ctx
	return nil
}

func (i *ExitRelayInstance) CloseRuntime() error {
	if i == nil {
		return nil
	}
	var closeErr error
	if i.Device != nil {
		closeErr = i.Device.Close()
		i.Device = nil
	}
	i.AppliedPeers = nil
	if i.PrivateKey != "" && i.PublicKey != "" && i.Phase != "error" {
		i.Phase = "runtime-prepared"
	} else if i.Phase != "error" {
		i.Phase = "planned"
	}
	return closeErr
}

func (i *ExitRelayInstance) desiredPeers() ([]wg.PeerConfig, error) {
	if i == nil {
		return nil, nil
	}
	if strings.TrimSpace(i.ExitNodePublicKey) == "" {
		return nil, fmt.Errorf("exit node public key is empty")
	}
	peers := make([]wg.PeerConfig, 0, len(i.AttachedClients)+1)
	peers = append(peers, wg.PeerConfig{
		PublicKey:  i.ExitNodePublicKey,
		AllowedIPs: []string{"0.0.0.0/1", "128.0.0.0/1"},
	})
	for _, client := range i.AttachedClients {
		if strings.TrimSpace(client.WireGuardPublicKey) == "" {
			return nil, fmt.Errorf("client %s public key is empty", client.NodeID)
		}
		peers = append(peers, wg.PeerConfig{
			PublicKey:  client.WireGuardPublicKey,
			AllowedIPs: []string{client.VirtualIP + "/32"},
		})
	}
	return peers, nil
}

func exitRelayPrivateKeyPath(basePath, exitNodeID string) string {
	dir := filepath.Dir(basePath)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, fmt.Sprintf("easytunnel-exit-%s.key", relayInstanceIDSuffix(exitNodeID, 12)))
}

func relayInstanceInterfaceBase(exitNodeID string) string {
	return formatRelayInstanceInterfaceName("etx", relayInstanceIDSuffix(exitNodeID, 8))
}

func formatRelayInstanceInterfaceName(prefix string, suffix any) string {
	value := fmt.Sprintf("%s%s", prefix, suffix)
	if len(value) <= 15 {
		return value
	}
	return value[:15]
}

func relayInstanceIDSuffix(value string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(value))
	for _, ch := range strings.ToLower(value) {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			builder.WriteRune(ch)
		}
	}
	clean := builder.String()
	if clean == "" {
		clean = fmt.Sprintf("%x", stableExitRelayHash(value))
	}
	if len(clean) <= maxLen {
		return clean
	}
	return clean[:maxLen]
}

func stableExitRelayHash(value string) uint32 {
	hasher := fnv.New32a()
	_, _ = hasher.Write([]byte(value))
	return hasher.Sum32()
}
