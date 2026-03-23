package agent

import (
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"easytunnel/internal/config"
	controlclient "easytunnel/internal/control/client"
	"easytunnel/internal/model"
	"easytunnel/internal/platform"
	"easytunnel/internal/route"
	"easytunnel/internal/state"
	"easytunnel/internal/wg"
	"easytunnel/internal/wgkey"
)

type State string

const (
	StateIdle          State = "idle"
	StateInitializing  State = "initializing"
	StateRegistering   State = "registering"
	StateConfiguring   State = "configuring"
	StateConnected     State = "connected"
	StateReconfiguring State = "reconfiguring"
	StateDisconnected  State = "disconnected"
	StateShuttingDown  State = "shutting_down"
	StateError         State = "error"
)

type Runner struct {
	cfg               *config.ClientConfig
	store             *state.Store
	client            *controlclient.Client
	network           platform.NetworkManager
	routes            *route.Manager
	wgDevice          *wg.Device
	state             State
	lastConf          *model.ConfigResponse
	tunnelReady       bool
	forwardRuleConfig *platform.ForwardRuleConfig
	natConfig         *platform.NATConfig
	forwardingManaged bool
}

func New(cfg *config.ClientConfig) *Runner {
	network := platform.NewNetworkManager(cfg.Platform)
	return &Runner{
		cfg:     cfg,
		store:   state.New(cfg.StatePath),
		client:  controlclient.New(cfg.ControlURL),
		network: network,
		routes:  route.New(network, defaultInterfaceName),
		state:   StateIdle,
	}
}

const defaultInterfaceName = "easytunnel0"

func (r *Runner) Run(ctx context.Context) error {
	r.state = StateInitializing
	var localState *state.LocalState
	if err := r.network.Initialize(ctx); err != nil {
		return err
	}
	defer func() {
		if err := r.routes.Apply(context.Background(), nil); err != nil {
			log.Printf("remove managed routes: %v", err)
		}
		if localState != nil {
			localState.RouteSnapshot = r.routes.PersistedSnapshot()
			if err := r.store.Save(localState); err != nil {
				log.Printf("save local state after route cleanup: %v", err)
			}
		}
		if err := r.teardownExitServices(context.Background()); err != nil {
			log.Printf("teardown exit services: %v", err)
		}
		if r.wgDevice != nil {
			if err := r.wgDevice.Close(); err != nil {
				log.Printf("close wireguard device: %v", err)
			}
			r.wgDevice = nil
		}
		if err := r.network.Close(); err != nil {
			log.Printf("close network manager: %v", err)
		}
	}()

	var err error
	localState, err = r.store.Load()
	if err != nil {
		return err
	}
	if err := r.routes.PrepareRecovery(localState.RouteSnapshot); err != nil {
		return fmt.Errorf("prepare route recovery: %w", err)
	}
	privateKeyPath := r.cfg.PrivateKeyPath
	if privateKeyPath == "" {
		privateKeyPath = "easytunnel.key"
	}
	privateKey, err := wgkey.EnsurePrivateKey(privateKeyPath)
	if err != nil {
		return err
	}
	publicKey, err := wgkey.PublicFromPrivate(privateKey)
	if err != nil {
		return err
	}
	localState.PrivateKeyPath = privateKeyPath

	log.Printf("agent starting: node=%s platform=%s role=%s", r.cfg.NodeName, r.cfg.Platform, r.cfg.Role)
	if localState.NodeID == "" {
		r.state = StateRegistering
		registerResp, err := r.client.Register(ctx, model.RegisterRequest{
			BootstrapToken:     r.cfg.BootstrapToken,
			NodeName:           r.cfg.NodeName,
			Platform:           model.Platform(r.cfg.Platform),
			Role:               model.NodeRole(r.cfg.Role),
			WireGuardPublicKey: publicKey,
			AdvertiseExitNode:  r.cfg.Role == string(model.RoleExitNode),
		})
		if err != nil {
			r.state = StateError
			return err
		}
		localState.NodeID = registerResp.NodeID
		localState.AuthToken = registerResp.AuthToken
		localState.VirtualIP = registerResp.VirtualIP
		localState.LastAppliedConfigVersion = registerResp.ConfigVersion
		if err := r.store.Save(localState); err != nil {
			return err
		}
	} else {
		r.state = StateConfiguring
		log.Printf("resuming existing node id=%s", localState.NodeID)
	}
	r.client.SetCredentials(localState.NodeID, localState.AuthToken)

	configResp, changed, err := r.client.CurrentConfig(ctx, 0)
	if err != nil {
		return err
	}
	if changed {
		configResp, err = r.syncPreferredExitNode(ctx, configResp)
		if err != nil {
			return err
		}
		r.lastConf = configResp
		if err := r.applyConfig(ctx, privateKey, configResp); err != nil {
			r.tunnelReady = false
			log.Printf("apply initial config failed: %v", err)
		} else {
			r.tunnelReady = true
		}
		localState.LastAppliedConfigVersion = configResp.Version
		localState.SelectedExitNodeID = configResp.SelectedExitNodeID
		localState.RouteSnapshot = r.routes.PersistedSnapshot()
		if err := r.store.Save(localState); err != nil {
			return err
		}
	}
	r.state = StateConnected
	log.Printf("agent registered: node_id=%s virtual_ip=%s", localState.NodeID, localState.VirtualIP)

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.state = StateShuttingDown
			log.Printf("agent shutting down")
			return nil
		case <-ticker.C:
			hbResp, err := r.client.Heartbeat(ctx, model.HeartbeatRequest{
				Status:             string(model.StatusHealthy),
				LastConfigVersion:  localState.LastAppliedConfigVersion,
				TunnelReady:        r.tunnelReady,
				UsingExitNode:      localState.SelectedExitNodeID != "",
				SelectedExitNodeID: localState.SelectedExitNodeID,
			})
			if err != nil {
				r.state = StateDisconnected
				log.Printf("heartbeat failed: %v", err)
				continue
			}
			if hbResp.ConfigChanged {
				cfgResp, changed, err := r.client.CurrentConfig(ctx, localState.LastAppliedConfigVersion)
				if err != nil {
					log.Printf("config refresh failed: %v", err)
					continue
				}
				if changed {
					r.state = StateReconfiguring
					cfgResp, err = r.syncPreferredExitNode(ctx, cfgResp)
					if err != nil {
						log.Printf("sync preferred exit node failed: %v", err)
						continue
					}
					r.lastConf = cfgResp
					if err := r.applyConfig(ctx, privateKey, cfgResp); err != nil {
						r.tunnelReady = false
						log.Printf("apply config failed: %v", err)
					} else {
						r.tunnelReady = true
					}
					localState.LastAppliedConfigVersion = cfgResp.Version
					localState.SelectedExitNodeID = cfgResp.SelectedExitNodeID
					localState.RouteSnapshot = r.routes.PersistedSnapshot()
					if err := r.store.Save(localState); err != nil {
						return err
					}
					r.state = StateConnected
					log.Printf("applied config version=%d routes=%d peers=%d", cfgResp.Version, len(cfgResp.Routes), len(cfgResp.Peers))
				}
			}
			if r.state == StateDisconnected {
				r.state = StateConnected
			}
			log.Printf("agent heartbeat ok config_version=%d", localState.LastAppliedConfigVersion)
		}
	}
}

func (r *Runner) applyConfig(ctx context.Context, privateKey string, cfgResp *model.ConfigResponse) error {
	if cfgResp == nil {
		return nil
	}
	previousRouteSnapshot := r.routes.Snapshot()
	previousExitState := exitServiceSnapshot{forwardRuleConfig: cloneForwardRuleConfig(r.forwardRuleConfig), natConfig: cloneNATConfig(r.natConfig), forwardingManaged: r.forwardingManaged}
	wgCfg, ok := wireGuardConfigFromControl(privateKey, cfgResp)
	if !ok {
		log.Printf("wireguard peer config is empty, skip dataplane apply and stay in control-plane-only mode")
		return nil
	}

	if r.wgDevice == nil {
		device, err := wg.New(wgCfg)
		if err != nil {
			return err
		}
		r.wgDevice = device
	} else {
		if err := r.wgDevice.ApplyConfig(wgCfg); err != nil {
			return err
		}
	}
	r.routes.SetInterfaceName(wgCfg.InterfaceName)

	vpnIP := net.ParseIP(cfgResp.Self.VirtualIP)
	if vpnIP == nil {
		return nil
	}
	if err := r.network.SetInterfaceAddress(ctx, wgCfg.InterfaceName, vpnIP, 24); err != nil {
		return err
	}
	if err := r.routes.Apply(ctx, cfgResp.Routes); err != nil {
		return err
	}
	if err := r.configureExitServices(ctx, cfgResp); err != nil {
		rollbackErr := r.rollbackApplyConfig(ctx, previousRouteSnapshot, previousExitState)
		if rollbackErr != nil {
			return fmt.Errorf("configure exit services: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("configure exit services: %w", err)
	}
	return nil
}

func (r *Runner) syncPreferredExitNode(ctx context.Context, cfgResp *model.ConfigResponse) (*model.ConfigResponse, error) {
	if cfgResp == nil || strings.TrimSpace(r.cfg.PreferredExitNode) == "" {
		return cfgResp, nil
	}
	desired := strings.TrimSpace(r.cfg.PreferredExitNode)
	desiredNodeID := resolvePreferredExitNode(cfgResp.ExitNodes, desired)
	if desiredNodeID == "" {
		log.Printf("preferred_exit_node=%q not found in advertised exit nodes", desired)
		return cfgResp, nil
	}
	if desiredNodeID == cfgResp.SelectedExitNodeID {
		return cfgResp, nil
	}
	resp, err := r.client.SelectExitNode(ctx, model.ExitNodeSelectionRequest{ExitNodeID: desiredNodeID, Enabled: true})
	if err != nil {
		return nil, err
	}
	refreshed, changed, err := r.client.CurrentConfig(ctx, resp.ConfigVersion-1)
	if err != nil {
		return nil, err
	}
	if !changed || refreshed == nil {
		return cfgResp, nil
	}
	return refreshed, nil
}

func resolvePreferredExitNode(exitNodes []model.PeerInfo, preferred string) string {
	for _, peer := range exitNodes {
		if peer.NodeID == preferred || peer.NodeName == preferred {
			return peer.NodeID
		}
	}
	return ""
}

func (r *Runner) configureExitServices(ctx context.Context, cfgResp *model.ConfigResponse) error {
	if cfgResp == nil || cfgResp.Self.Role != model.RoleExitNode {
		return r.teardownExitServices(ctx)
	}
	overlayCIDR := overlayCIDRFromRoutes(cfgResp.Routes)
	if overlayCIDR == nil {
		return nil
	}
	routeInfo, err := r.network.LookupRoute(ctx, defaultEgressProbeIP())
	if err != nil {
		return err
	}
	if routeInfo == nil || routeInfo.Interface == "" {
		return nil
	}
	forwardingEnabled, err := r.network.ForwardingEnabled(ctx)
	if err != nil {
		return err
	}
	if !forwardingEnabled {
		if err := r.network.EnableForwarding(ctx); err != nil {
			return err
		}
		r.forwardingManaged = true
	}
	forwardCfg := &platform.ForwardRuleConfig{Enabled: true, Inbound: tunnelInterfaceName(cfgResp), Outbound: routeInfo.Interface, SourceCIDR: overlayCIDR}
	if err := r.network.ApplyForwardRules(ctx, *forwardCfg); err != nil {
		return err
	}
	r.forwardRuleConfig = forwardCfg
	natCfg := buildExitNATConfig(routeInfo, overlayCIDR)
	if err := r.network.ApplyNAT(ctx, *natCfg); err != nil {
		return err
	}
	r.natConfig = natCfg
	return nil
}

func (r *Runner) teardownExitServices(ctx context.Context) error {
	var firstErr error
	if r.natConfig != nil {
		removeErr := r.network.RemoveNAT(ctx, *r.natConfig)
		if removeErr != nil {
			firstErr = removeErr
		}
		r.natConfig = nil
	}
	if r.forwardRuleConfig != nil {
		removeErr := r.network.RemoveForwardRules(ctx, *r.forwardRuleConfig)
		if removeErr != nil && firstErr == nil {
			firstErr = removeErr
		}
		r.forwardRuleConfig = nil
	}
	if r.forwardingManaged {
		if err := r.network.DisableForwarding(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
		r.forwardingManaged = false
	}
	return firstErr
}

type exitServiceSnapshot struct {
	forwardRuleConfig *platform.ForwardRuleConfig
	natConfig         *platform.NATConfig
	forwardingManaged bool
}

func cloneForwardRuleConfig(cfg *platform.ForwardRuleConfig) *platform.ForwardRuleConfig {
	if cfg == nil {
		return nil
	}
	cloned := &platform.ForwardRuleConfig{Enabled: cfg.Enabled, Inbound: cfg.Inbound, Outbound: cfg.Outbound}
	if cfg.SourceCIDR != nil {
		cidrCopy := *cfg.SourceCIDR
		cidrCopy.IP = append(net.IP(nil), cfg.SourceCIDR.IP...)
		cloned.SourceCIDR = &cidrCopy
	}
	return cloned
}

func cloneNATConfig(cfg *platform.NATConfig) *platform.NATConfig {
	if cfg == nil {
		return nil
	}
	cloned := &platform.NATConfig{Enabled: cfg.Enabled, Outbound: cfg.Outbound}
	cloned.Mode = cfg.Mode
	if cfg.SourceCIDR != nil {
		cidrCopy := *cfg.SourceCIDR
		cidrCopy.IP = append(net.IP(nil), cfg.SourceCIDR.IP...)
		cloned.SourceCIDR = &cidrCopy
	}
	if cfg.ToSource != nil {
		cloned.ToSource = append(net.IP(nil), cfg.ToSource...)
	}
	return cloned
}

func (r *Runner) rollbackApplyConfig(ctx context.Context, previousRouteSnapshot route.Snapshot, previousExitState exitServiceSnapshot) error {
	var firstErr error
	if err := r.rollbackExitServices(ctx, previousExitState); err != nil {
		firstErr = err
	}
	if err := r.routes.Restore(ctx, previousRouteSnapshot); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (r *Runner) rollbackExitServices(ctx context.Context, previous exitServiceSnapshot) error {
	var firstErr error
	currentForwardRules := cloneForwardRuleConfig(r.forwardRuleConfig)
	currentNAT := cloneNATConfig(r.natConfig)
	if currentNAT != nil && !sameNATConfig(currentNAT, previous.natConfig) {
		if err := r.network.RemoveNAT(ctx, *currentNAT); err != nil {
			firstErr = err
		}
	}
	if currentForwardRules != nil && !sameForwardRuleConfig(currentForwardRules, previous.forwardRuleConfig) {
		if err := r.network.RemoveForwardRules(ctx, *currentForwardRules); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if previous.forwardRuleConfig != nil && !sameForwardRuleConfig(previous.forwardRuleConfig, currentForwardRules) {
		if err := r.network.ApplyForwardRules(ctx, *previous.forwardRuleConfig); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if previous.natConfig != nil && !sameNATConfig(previous.natConfig, currentNAT) {
		if err := r.network.ApplyNAT(ctx, *previous.natConfig); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if r.forwardingManaged && !previous.forwardingManaged {
		if err := r.network.DisableForwarding(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if !r.forwardingManaged && previous.forwardingManaged {
		if err := r.network.EnableForwarding(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	r.forwardRuleConfig = cloneForwardRuleConfig(previous.forwardRuleConfig)
	r.natConfig = cloneNATConfig(previous.natConfig)
	r.forwardingManaged = previous.forwardingManaged
	return firstErr
}

func sameForwardRuleConfig(left, right *platform.ForwardRuleConfig) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Enabled != right.Enabled || left.Inbound != right.Inbound || left.Outbound != right.Outbound {
		return false
	}
	if left.SourceCIDR == nil || right.SourceCIDR == nil {
		return left.SourceCIDR == right.SourceCIDR
	}
	return left.SourceCIDR.String() == right.SourceCIDR.String()
}

func sameNATConfig(left, right *platform.NATConfig) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Enabled != right.Enabled || left.Mode != right.Mode || left.Outbound != right.Outbound {
		return false
	}
	if left.SourceCIDR == nil || right.SourceCIDR == nil {
		return left.SourceCIDR == right.SourceCIDR
	}
	if left.SourceCIDR.String() != right.SourceCIDR.String() {
		return false
	}
	if left.ToSource == nil || right.ToSource == nil {
		return left.ToSource == nil && right.ToSource == nil
	}
	return left.ToSource.String() == right.ToSource.String()
}

func overlayCIDRFromRoutes(routes []model.RouteSpec) *net.IPNet {
	for _, routeSpec := range routes {
		if routeSpec.Via != "relay" || routeSpec.CIDR == "0.0.0.0/0" {
			continue
		}
		_, cidr, err := net.ParseCIDR(routeSpec.CIDR)
		if err == nil {
			return cidr
		}
	}
	_, cidr, err := net.ParseCIDR("10.10.0.0/24")
	if err != nil {
		return nil
	}
	return cidr
}

func defaultEgressProbeIP() net.IP {
	return net.ParseIP("8.8.8.8")
}

func buildExitNATConfig(routeInfo *platform.RouteInfo, overlayCIDR *net.IPNet) *platform.NATConfig {
	config := &platform.NATConfig{Enabled: true, Mode: platform.NATModeMasquerade, SourceCIDR: overlayCIDR}
	if routeInfo == nil {
		return config
	}
	config.Outbound = routeInfo.Interface
	if routeInfo.PreferredSource != nil {
		config.Mode = platform.NATModeSNAT
		config.ToSource = append(net.IP(nil), routeInfo.PreferredSource...)
	}
	return config
}

func tunnelInterfaceName(cfgResp *model.ConfigResponse) string {
	if cfgResp != nil && cfgResp.OverlayWireGuard != nil && strings.TrimSpace(cfgResp.OverlayWireGuard.InterfaceName) != "" {
		return strings.TrimSpace(cfgResp.OverlayWireGuard.InterfaceName)
	}
	if cfgResp != nil && cfgResp.WireGuard != nil && strings.TrimSpace(cfgResp.WireGuard.InterfaceName) != "" {
		return strings.TrimSpace(cfgResp.WireGuard.InterfaceName)
	}
	return defaultInterfaceName
}

func peerConfigsFromModel(peers []model.WireGuardPeerConfig) []wg.PeerConfig {
	converted := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		if strings.TrimSpace(peer.PublicKey) == "" {
			continue
		}
		converted = append(converted, wg.PeerConfig{
			PublicKey:           peer.PublicKey,
			Endpoint:            peer.Endpoint,
			AllowedIPs:          append([]string(nil), peer.AllowedIPs...),
			PersistentKeepalive: peer.PersistentKeepalive,
		})
	}
	return converted
}

func exitAttachmentPeerFromConfig(cfgResp *model.ConfigResponse) (wg.PeerConfig, bool) {
	if cfgResp == nil || cfgResp.SelectedExitAttachment == nil {
		return wg.PeerConfig{}, false
	}
	attachment := cfgResp.SelectedExitAttachment
	if strings.TrimSpace(attachment.RelayPublicKey) == "" || strings.TrimSpace(attachment.RelayEndpoint) == "" {
		return wg.PeerConfig{}, false
	}
	allowedIPs := make([]string, 0, len(attachment.AllowedIPs))
	for _, allowedIP := range attachment.AllowedIPs {
		if strings.TrimSpace(allowedIP) == "" {
			continue
		}
		allowedIPs = append(allowedIPs, allowedIP)
	}
	if len(allowedIPs) == 0 {
		return wg.PeerConfig{}, false
	}
	return wg.PeerConfig{
		PublicKey:           attachment.RelayPublicKey,
		Endpoint:            attachment.RelayEndpoint,
		AllowedIPs:          allowedIPs,
		PersistentKeepalive: attachment.PersistentKeepalive,
	}, true
}

func hostedAttachmentPeersFromConfig(cfgResp *model.ConfigResponse) []wg.PeerConfig {
	if cfgResp == nil || len(cfgResp.HostedExitAttachments) == 0 {
		return nil
	}
	peers := make([]wg.PeerConfig, 0, len(cfgResp.HostedExitAttachments))
	for _, attachment := range cfgResp.HostedExitAttachments {
		if strings.TrimSpace(attachment.RelayPublicKey) == "" || strings.TrimSpace(attachment.RelayEndpoint) == "" {
			continue
		}
		allowedIPs := make([]string, 0, len(attachment.AllowedIPs))
		for _, allowedIP := range attachment.AllowedIPs {
			if strings.TrimSpace(allowedIP) == "" {
				continue
			}
			allowedIPs = append(allowedIPs, allowedIP)
		}
		if len(allowedIPs) == 0 {
			continue
		}
		peers = append(peers, wg.PeerConfig{
			PublicKey:           attachment.RelayPublicKey,
			Endpoint:            attachment.RelayEndpoint,
			AllowedIPs:          allowedIPs,
			PersistentKeepalive: attachment.PersistentKeepalive,
		})
	}
	return peers
}

func hasExitAttachment(cfgResp *model.ConfigResponse) bool {
	_, ok := exitAttachmentPeerFromConfig(cfgResp)
	return ok
}

func isAttachmentDefaultCIDR(cidr string) bool {
	trimmed := strings.TrimSpace(cidr)
	switch trimmed {
	case "0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1":
		return true
	default:
		return false
	}
}

func stripDefaultAllowedIPsFromPeers(peers []wg.PeerConfig) []wg.PeerConfig {
	if len(peers) == 0 {
		return peers
	}
	trimmed := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		copyPeer := wg.PeerConfig{
			PublicKey:           peer.PublicKey,
			Endpoint:            peer.Endpoint,
			PersistentKeepalive: peer.PersistentKeepalive,
		}
		if len(peer.AllowedIPs) > 0 {
			copyPeer.AllowedIPs = make([]string, 0, len(peer.AllowedIPs))
			for _, allowedIP := range peer.AllowedIPs {
				if isAttachmentDefaultCIDR(allowedIP) {
					continue
				}
				copyPeer.AllowedIPs = append(copyPeer.AllowedIPs, allowedIP)
			}
		}
		trimmed = append(trimmed, copyPeer)
	}
	return trimmed
}

func appendPeerIfMissing(peers []wg.PeerConfig, candidate wg.PeerConfig) []wg.PeerConfig {
	if strings.TrimSpace(candidate.PublicKey) == "" {
		return peers
	}
	for _, peer := range peers {
		if peer.PublicKey == candidate.PublicKey {
			return peers
		}
	}
	return append(peers, candidate)
}

func collectAllowedIPs(routes []model.RouteSpec) []string {
	if len(routes) == 0 {
		return []string{"10.10.0.0/24"}
	}
	allowed := make([]string, 0, len(routes))
	for _, routeSpec := range routes {
		if routeSpec.Via == "relay" {
			allowed = append(allowed, routeSpec.CIDR)
		}
	}
	if len(allowed) == 0 {
		allowed = append(allowed, "10.10.0.0/24")
	}
	return allowed
}

func collectOverlayAllowedIPs(routes []model.RouteSpec, useAttachment bool) []string {
	allowed := collectAllowedIPs(routes)
	if !useAttachment {
		return allowed
	}
	trimmed := make([]string, 0, len(allowed))
	for _, cidr := range allowed {
		if isAttachmentDefaultCIDR(cidr) {
			continue
		}
		trimmed = append(trimmed, cidr)
	}
	if len(trimmed) == 0 {
		trimmed = append(trimmed, "10.10.0.0/24")
	}
	return trimmed
}

func wireGuardPeersFromConfig(cfgResp *model.ConfigResponse) []wg.PeerConfig {
	if cfgResp == nil {
		return nil
	}
	useAttachment := hasExitAttachment(cfgResp)
	if cfgResp.OverlayWireGuard != nil {
		peers := peerConfigsFromModel(cfgResp.OverlayWireGuard.Peers)
		if useAttachment {
			peers = stripDefaultAllowedIPsFromPeers(peers)
		}
		for _, hostedPeer := range hostedAttachmentPeersFromConfig(cfgResp) {
			peers = appendPeerIfMissing(peers, hostedPeer)
		}
		if attachmentPeer, ok := exitAttachmentPeerFromConfig(cfgResp); ok {
			peers = appendPeerIfMissing(peers, attachmentPeer)
		}
		if len(peers) > 0 {
			return peers
		}
	}
	if len(cfgResp.WireGuardPeers) > 0 {
		peers := peerConfigsFromModel(cfgResp.WireGuardPeers)
		if useAttachment {
			peers = stripDefaultAllowedIPsFromPeers(peers)
		}
		for _, hostedPeer := range hostedAttachmentPeersFromConfig(cfgResp) {
			peers = appendPeerIfMissing(peers, hostedPeer)
		}
		if attachmentPeer, ok := exitAttachmentPeerFromConfig(cfgResp); ok {
			peers = appendPeerIfMissing(peers, attachmentPeer)
		}
		return peers
	}
	if strings.TrimSpace(cfgResp.Relay.PublicKey) == "" {
		if attachmentPeer, ok := exitAttachmentPeerFromConfig(cfgResp); ok {
			return []wg.PeerConfig{attachmentPeer}
		}
		return nil
	}
	peers := []wg.PeerConfig{{
		PublicKey:           cfgResp.Relay.PublicKey,
		Endpoint:            cfgResp.Relay.Endpoint,
		AllowedIPs:          collectOverlayAllowedIPs(cfgResp.Routes, useAttachment),
		PersistentKeepalive: 25,
	}}
	for _, hostedPeer := range hostedAttachmentPeersFromConfig(cfgResp) {
		peers = appendPeerIfMissing(peers, hostedPeer)
	}
	if attachmentPeer, ok := exitAttachmentPeerFromConfig(cfgResp); ok {
		peers = appendPeerIfMissing(peers, attachmentPeer)
	}
	return peers
}

func wireGuardConfigFromControl(privateKey string, cfgResp *model.ConfigResponse) (wg.Config, bool) {
	if cfgResp == nil {
		return wg.Config{}, false
	}
	useAttachment := hasExitAttachment(cfgResp)
	if cfgResp.OverlayWireGuard != nil {
		interfaceName := strings.TrimSpace(cfgResp.OverlayWireGuard.InterfaceName)
		if interfaceName == "" {
			interfaceName = defaultInterfaceName
		}
		peers := peerConfigsFromModel(cfgResp.OverlayWireGuard.Peers)
		if useAttachment {
			peers = stripDefaultAllowedIPsFromPeers(peers)
		}
		for _, hostedPeer := range hostedAttachmentPeersFromConfig(cfgResp) {
			peers = appendPeerIfMissing(peers, hostedPeer)
		}
		if attachmentPeer, ok := exitAttachmentPeerFromConfig(cfgResp); ok {
			peers = appendPeerIfMissing(peers, attachmentPeer)
		}
		if len(peers) == 0 {
			return wg.Config{}, false
		}
		return wg.Config{
			InterfaceName: interfaceName,
			PrivateKey:    privateKey,
			ListenPort:    cfgResp.OverlayWireGuard.ListenPort,
			MTU:           cfgResp.OverlayWireGuard.MTU,
			Peers:         peers,
		}, true
	}
	if cfgResp.WireGuard != nil {
		interfaceName := strings.TrimSpace(cfgResp.WireGuard.InterfaceName)
		if interfaceName == "" {
			interfaceName = defaultInterfaceName
		}
		peers := peerConfigsFromModel(cfgResp.WireGuard.Peers)
		if useAttachment {
			peers = stripDefaultAllowedIPsFromPeers(peers)
		}
		for _, hostedPeer := range hostedAttachmentPeersFromConfig(cfgResp) {
			peers = appendPeerIfMissing(peers, hostedPeer)
		}
		if attachmentPeer, ok := exitAttachmentPeerFromConfig(cfgResp); ok {
			peers = appendPeerIfMissing(peers, attachmentPeer)
		}
		if len(peers) == 0 {
			return wg.Config{}, false
		}
		return wg.Config{
			InterfaceName: interfaceName,
			PrivateKey:    privateKey,
			ListenPort:    cfgResp.WireGuard.ListenPort,
			MTU:           cfgResp.WireGuard.MTU,
			Peers:         peers,
		}, true
	}
	peers := wireGuardPeersFromConfig(cfgResp)
	if len(peers) == 0 {
		return wg.Config{}, false
	}
	return wg.Config{
		InterfaceName: defaultInterfaceName,
		PrivateKey:    privateKey,
		Peers:         peers,
	}, true
}
