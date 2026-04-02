package agent

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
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
	cfg                       *config.ClientConfig
	store                     *state.Store
	client                    *controlclient.Client
	network                   platform.NetworkManager
	routes                    *route.Manager
	wgDevice                  *wg.Device
	state                     State
	lastConf                  *model.ConfigResponse
	tunnelReady               bool
	dnsConfig                 *platform.DNSConfig
	selectedExitTunnelConfigs []platform.IPTunnelConfig
	forwardRuleConfigs        []platform.ForwardRuleConfig
	hostedExitTunnelConfigs   []platform.IPTunnelConfig
	natConfigs                []platform.NATConfig
	forwardingManaged         bool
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
		if err := r.network.Close(); err != nil {
			log.Printf("close network manager: %v", err)
		}
	}()

	defer func() {
		if localState != nil && localState.NodeID != "" {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.unregisterNode(shutdownCtx, localState); err != nil {
				log.Printf("unregister node: %v", err)
			} else {
				clearRegistrationState(localState)
			}
		}
		if err := r.cleanupRuntime(context.Background(), localState, false); err != nil {
			log.Printf("shutdown cleanup: %v", err)
		}
		if localState != nil {
			if err := persistRuntimeState(r.store, localState, r); err != nil {
				log.Printf("save local state after route cleanup: %v", err)
			}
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
	if err := r.loadPersistedTunnelServiceSnapshotFromConfig(localState.ExitServiceSnapshot, localState.LastReceivedConfig); err != nil {
		return fmt.Errorf("prepare tunnel service recovery: %w", err)
	}
	if err := r.loadPersistedDNSConfig(localState.DNSSnapshot); err != nil {
		return fmt.Errorf("prepare dns recovery: %w", err)
	}
	if localState.RouteSnapshot != nil || localState.ExitServiceSnapshot != nil || localState.DNSSnapshot != nil {
		if err := r.cleanupRuntime(ctx, localState, true); err != nil {
			return fmt.Errorf("cleanup recovered runtime state: %w", err)
		}
		if err := persistRuntimeState(r.store, localState, r); err != nil {
			return fmt.Errorf("save local state after runtime cleanup: %w", err)
		}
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
	if registrationIdentityChanged(localState, r.cfg) {
		log.Printf("registration identity changed, unregistering old node id=%s before re-register", localState.NodeID)
		if err := r.unregisterNode(ctx, localState); err != nil && !controlclient.IsStatusError(err, http.StatusUnauthorized) && !controlclient.IsStatusError(err, http.StatusNotFound) {
			return fmt.Errorf("unregister node before re-register: %w", err)
		}
		clearRegistrationState(localState)
		if err := r.store.Save(localState); err != nil {
			return err
		}
	}

	log.Printf("agent starting: node=%s platform=%s role=%s", r.cfg.NodeName, r.cfg.Platform, r.cfg.Role)
	if localState.NodeID == "" {
		if err := r.registerNode(ctx, localState, publicKey); err != nil {
			r.state = StateError
			return err
		}
	} else {
		r.state = StateConfiguring
		log.Printf("resuming existing node id=%s", localState.NodeID)
	}
	r.client.SetCredentials(localState.NodeID, localState.AuthToken)

	configResp, changed, err := r.client.CurrentConfig(ctx, 0)
	if err != nil {
		if controlclient.IsStatusError(err, http.StatusUnauthorized) {
			clearRegistrationState(localState)
			if saveErr := r.store.Save(localState); saveErr != nil {
				return saveErr
			}
			if regErr := r.registerNode(ctx, localState, publicKey); regErr != nil {
				return regErr
			}
			r.client.SetCredentials(localState.NodeID, localState.AuthToken)
			configResp, changed, err = r.client.CurrentConfig(ctx, 0)
		}
		if err != nil {
			return err
		}
	}
	if changed {
		configResp, err = r.syncPreferredExitNode(ctx, configResp)
		if err != nil {
			return err
		}
		r.lastConf = configResp
		if err := persistReceivedConfig(r.store, localState, configResp); err != nil {
			return err
		}
		if err := r.applyConfig(ctx, privateKey, configResp); err != nil {
			r.tunnelReady = false
			log.Printf("apply initial config failed: %v", err)
		} else {
			r.tunnelReady = true
		}
		localState.LastAppliedConfigVersion = configResp.Version
		localState.SelectedExitNodeID = configResp.SelectedExitNodeID
		persistRegistrationIdentity(localState, r.cfg)
		if err := persistRuntimeState(r.store, localState, r); err != nil {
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
				if controlclient.IsStatusError(err, http.StatusUnauthorized) {
					clearRegistrationState(localState)
					if saveErr := r.store.Save(localState); saveErr != nil {
						return saveErr
					}
					if regErr := r.registerNode(ctx, localState, publicKey); regErr != nil {
						log.Printf("re-register after unauthorized heartbeat failed: %v", regErr)
						r.state = StateDisconnected
						continue
					}
					r.client.SetCredentials(localState.NodeID, localState.AuthToken)
					continue
				}
				r.state = StateDisconnected
				log.Printf("heartbeat failed: %v", err)
				continue
			}
			if hbResp.ConfigChanged {
				cfgResp, changed, err := r.client.CurrentConfig(ctx, localState.LastAppliedConfigVersion)
				if err != nil {
					if controlclient.IsStatusError(err, http.StatusUnauthorized) {
						clearRegistrationState(localState)
						if saveErr := r.store.Save(localState); saveErr != nil {
							return saveErr
						}
						if regErr := r.registerNode(ctx, localState, publicKey); regErr != nil {
							log.Printf("re-register after unauthorized config refresh failed: %v", regErr)
							continue
						}
						r.client.SetCredentials(localState.NodeID, localState.AuthToken)
						continue
					}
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
					if err := persistReceivedConfig(r.store, localState, cfgResp); err != nil {
						return err
					}
					if err := r.applyConfig(ctx, privateKey, cfgResp); err != nil {
						r.tunnelReady = false
						log.Printf("apply config failed: %v", err)
					} else {
						r.tunnelReady = true
					}
					localState.LastAppliedConfigVersion = cfgResp.Version
					localState.SelectedExitNodeID = cfgResp.SelectedExitNodeID
					persistRegistrationIdentity(localState, r.cfg)
					if err := persistRuntimeState(r.store, localState, r); err != nil {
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

func (r *Runner) registerNode(ctx context.Context, localState *state.LocalState, publicKey string) error {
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
		return err
	}
	localState.NodeID = registerResp.NodeID
	localState.AuthToken = registerResp.AuthToken
	localState.VirtualIP = registerResp.VirtualIP
	localState.LastAppliedConfigVersion = registerResp.ConfigVersion
	persistRegistrationIdentity(localState, r.cfg)
	return r.store.Save(localState)
}

func (r *Runner) unregisterNode(ctx context.Context, localState *state.LocalState) error {
	if localState == nil || localState.NodeID == "" || localState.AuthToken == "" {
		return nil
	}
	r.client.SetCredentials(localState.NodeID, localState.AuthToken)
	err := r.client.Unregister(ctx)
	if controlclient.IsStatusError(err, http.StatusUnauthorized) || controlclient.IsStatusError(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func registrationIdentityChanged(localState *state.LocalState, cfg *config.ClientConfig) bool {
	if localState == nil || cfg == nil || localState.NodeID == "" {
		return false
	}
	recordedName := strings.TrimSpace(localState.RegisteredNodeName)
	recordedRole := strings.TrimSpace(localState.RegisteredRole)
	recordedPlatform := strings.TrimSpace(localState.RegisteredPlatform)
	recordedAdvertise := localState.RegisteredAdvertiseExit
	if recordedName == "" && localState.LastReceivedConfig != nil {
		recordedName = strings.TrimSpace(localState.LastReceivedConfig.Self.Name)
		recordedRole = string(localState.LastReceivedConfig.Self.Role)
		recordedPlatform = string(localState.LastReceivedConfig.Self.Platform)
		recordedAdvertise = localState.LastReceivedConfig.Self.AdvertiseExitNode
	}
	if recordedName == "" && recordedRole == "" && recordedPlatform == "" {
		return false
	}
	return recordedName != strings.TrimSpace(cfg.NodeName) ||
		recordedRole != strings.TrimSpace(cfg.Role) ||
		recordedPlatform != strings.TrimSpace(cfg.Platform) ||
		recordedAdvertise != (cfg.Role == string(model.RoleExitNode))
}

func persistRegistrationIdentity(localState *state.LocalState, cfg *config.ClientConfig) {
	if localState == nil || cfg == nil {
		return
	}
	localState.RegisteredNodeName = strings.TrimSpace(cfg.NodeName)
	localState.RegisteredRole = strings.TrimSpace(cfg.Role)
	localState.RegisteredPlatform = strings.TrimSpace(cfg.Platform)
	localState.RegisteredAdvertiseExit = cfg.Role == string(model.RoleExitNode)
}

func clearRegistrationState(localState *state.LocalState) {
	if localState == nil {
		return
	}
	localState.NodeID = ""
	localState.AuthToken = ""
	localState.VirtualIP = ""
	localState.RegisteredNodeName = ""
	localState.RegisteredRole = ""
	localState.RegisteredPlatform = ""
	localState.RegisteredAdvertiseExit = false
	localState.LastReceivedConfigVersion = 0
	localState.LastAppliedConfigVersion = 0
	localState.SelectedExitNodeID = ""
	localState.LastReceivedConfig = nil
	localState.DNSSnapshot = nil
	localState.RouteSnapshot = nil
	localState.ExitServiceSnapshot = nil
}

func persistReceivedConfig(store *state.Store, localState *state.LocalState, cfgResp *model.ConfigResponse) error {
	if store == nil || localState == nil || cfgResp == nil {
		return nil
	}
	localState.LastReceivedConfigVersion = cfgResp.Version
	localState.LastReceivedConfig = cfgResp
	return store.Save(localState)
}

func persistRuntimeState(store *state.Store, localState *state.LocalState, runner *Runner) error {
	if store == nil || localState == nil || runner == nil {
		return nil
	}
	localState.RouteSnapshot = runner.routes.PersistedSnapshot()
	localState.DNSSnapshot = runner.persistedDNSConfig()
	localState.ExitServiceSnapshot = runner.persistedTunnelServiceSnapshot()
	return store.Save(localState)
}

func (r *Runner) cleanupRuntime(ctx context.Context, localState *state.LocalState, recovered bool) error {
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	recordErr(r.restoreManagedDNS(ctx))
	recordErr(r.routes.Apply(ctx, nil))
	recordErr(r.teardownSelectedExitTunnels(ctx))
	recordErr(r.teardownHostedExitServices(ctx))
	if recovered {
		recordErr(r.removeRecoveredOverlayInterface(ctx, localState))
	} else {
		recordErr(r.teardownOverlayInterface(ctx, localState))
	}
	return firstErr
}

func (r *Runner) teardownOverlayInterface(ctx context.Context, localState *state.LocalState) error {
	var firstErr error
	if r.wgDevice != nil {
		if err := r.wgDevice.Close(); err != nil {
			firstErr = err
		}
		r.wgDevice = nil
	}
	ifName := overlayInterfaceName(localState, r.lastConf)
	if err := r.network.RemoveInterface(ctx, ifName); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (r *Runner) removeRecoveredOverlayInterface(ctx context.Context, localState *state.LocalState) error {
	if r.wgDevice != nil {
		_ = r.wgDevice.Close()
		r.wgDevice = nil
	}
	return r.network.RemoveInterface(ctx, overlayInterfaceName(localState, r.lastConf))
}

func overlayInterfaceName(localState *state.LocalState, cfgResp *model.ConfigResponse) string {
	if cfgResp != nil {
		if cfgResp.OverlayWireGuard != nil && strings.TrimSpace(cfgResp.OverlayWireGuard.InterfaceName) != "" {
			return strings.TrimSpace(cfgResp.OverlayWireGuard.InterfaceName)
		}
		if cfgResp.WireGuard != nil && strings.TrimSpace(cfgResp.WireGuard.InterfaceName) != "" {
			return strings.TrimSpace(cfgResp.WireGuard.InterfaceName)
		}
	}
	if localState != nil && localState.LastReceivedConfig != nil {
		if localState.LastReceivedConfig.OverlayWireGuard != nil && strings.TrimSpace(localState.LastReceivedConfig.OverlayWireGuard.InterfaceName) != "" {
			return strings.TrimSpace(localState.LastReceivedConfig.OverlayWireGuard.InterfaceName)
		}
		if localState.LastReceivedConfig.WireGuard != nil && strings.TrimSpace(localState.LastReceivedConfig.WireGuard.InterfaceName) != "" {
			return strings.TrimSpace(localState.LastReceivedConfig.WireGuard.InterfaceName)
		}
	}
	return defaultInterfaceName
}

func (r *Runner) applyConfig(ctx context.Context, privateKey string, cfgResp *model.ConfigResponse) error {
	if cfgResp == nil {
		return nil
	}
	previousRouteSnapshot := r.routes.Snapshot()
	previousTunnelState := tunnelServiceSnapshot{
		dnsConfig:                 cloneDNSConfig(r.dnsConfig),
		selectedExitTunnelConfigs: cloneIPTunnelConfigs(r.selectedExitTunnelConfigs),
		forwardRuleConfigs:        cloneForwardRuleConfigs(r.forwardRuleConfigs),
		hostedExitTunnelConfigs:   cloneIPTunnelConfigs(r.hostedExitTunnelConfigs),
		natConfigs:                cloneNATConfigs(r.natConfigs),
		forwardingManaged:         r.forwardingManaged,
	}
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
	selectedTunnelConfigs, selectedExitIfName, selectedExitGateway, err := selectedExitTunnelConfigsFromConfig(cfgResp)
	if err != nil {
		return err
	}
	if err := r.applySelectedExitTunnels(ctx, selectedTunnelConfigs); err != nil {
		rollbackErr := r.rollbackApplyConfig(ctx, previousRouteSnapshot, previousTunnelState)
		if rollbackErr != nil {
			return fmt.Errorf("apply selected exit tunnels: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("apply selected exit tunnels: %w", err)
	}
	r.routes.SetExitRoute(selectedExitIfName, selectedExitGateway)
	if err := r.routes.Apply(ctx, cfgResp.Routes); err != nil {
		rollbackErr := r.rollbackApplyConfig(ctx, previousRouteSnapshot, previousTunnelState)
		if rollbackErr != nil {
			return fmt.Errorf("apply routes: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("apply routes: %w", err)
	}
	if err := r.configureHostedExitServices(ctx, cfgResp); err != nil {
		rollbackErr := r.rollbackApplyConfig(ctx, previousRouteSnapshot, previousTunnelState)
		if rollbackErr != nil {
			return fmt.Errorf("configure hosted exit services: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("configure hosted exit services: %w", err)
	}
	if err := r.applyManagedDNS(ctx, cfgResp); err != nil {
		rollbackErr := r.rollbackApplyConfig(ctx, previousRouteSnapshot, previousTunnelState)
		if rollbackErr != nil {
			return fmt.Errorf("apply dns: %w (rollback failed: %v)", err, rollbackErr)
		}
		return fmt.Errorf("apply dns: %w", err)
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

func (r *Runner) configureHostedExitServices(ctx context.Context, cfgResp *model.ConfigResponse) error {
	if cfgResp == nil || cfgResp.Self.Role != model.RoleExitNode {
		return nil
	}
	routeInfo, err := r.network.LookupRoute(ctx, defaultEgressProbeIP())
	if err != nil {
		return err
	}
	if routeInfo == nil || routeInfo.Interface == "" {
		return nil
	}
	if err := r.teardownHostedExitServices(ctx); err != nil {
		return err
	}
	tunnelConfigs, forwardingRules, natConfigs, err := hostedExitTunnelConfigsFromConfig(cfgResp, routeInfo)
	if err != nil {
		return err
	}
	if len(tunnelConfigs) == 0 {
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
	r.hostedExitTunnelConfigs = make([]platform.IPTunnelConfig, 0, len(tunnelConfigs))
	for _, tunnelCfg := range tunnelConfigs {
		if err := r.network.EnsureIPTunnel(ctx, tunnelCfg); err != nil {
			return err
		}
		r.hostedExitTunnelConfigs = append(r.hostedExitTunnelConfigs, tunnelCfg)
	}
	r.forwardRuleConfigs = make([]platform.ForwardRuleConfig, 0, len(forwardingRules))
	for _, forwardCfg := range forwardingRules {
		if err := r.network.ApplyForwardRules(ctx, forwardCfg); err != nil {
			return err
		}
		r.forwardRuleConfigs = append(r.forwardRuleConfigs, forwardCfg)
	}
	r.natConfigs = make([]platform.NATConfig, 0, len(natConfigs))
	for _, natCfg := range natConfigs {
		if err := r.network.ApplyNAT(ctx, natCfg); err != nil {
			return err
		}
		r.natConfigs = append(r.natConfigs, natCfg)
	}
	return nil
}

func (r *Runner) teardownHostedExitServices(ctx context.Context) error {
	var firstErr error
	for index := len(r.natConfigs) - 1; index >= 0; index-- {
		removeErr := r.network.RemoveNAT(ctx, r.natConfigs[index])
		if removeErr != nil && firstErr == nil {
			firstErr = removeErr
		}
	}
	r.natConfigs = nil
	for index := len(r.forwardRuleConfigs) - 1; index >= 0; index-- {
		removeErr := r.network.RemoveForwardRules(ctx, r.forwardRuleConfigs[index])
		if removeErr != nil && firstErr == nil {
			firstErr = removeErr
		}
	}
	r.forwardRuleConfigs = nil
	for index := len(r.hostedExitTunnelConfigs) - 1; index >= 0; index-- {
		removeErr := r.network.RemoveIPTunnel(ctx, r.hostedExitTunnelConfigs[index].Name)
		if removeErr != nil && firstErr == nil {
			firstErr = removeErr
		}
	}
	r.hostedExitTunnelConfigs = nil
	if r.forwardingManaged {
		if err := r.network.DisableForwarding(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
		r.forwardingManaged = false
	}
	return firstErr
}

func (r *Runner) teardownSelectedExitTunnels(ctx context.Context) error {
	var firstErr error
	for index := len(r.selectedExitTunnelConfigs) - 1; index >= 0; index-- {
		removeErr := r.network.RemoveIPTunnel(ctx, r.selectedExitTunnelConfigs[index].Name)
		if removeErr != nil && firstErr == nil {
			firstErr = removeErr
		}
	}
	r.selectedExitTunnelConfigs = nil
	return firstErr
}

type tunnelServiceSnapshot struct {
	dnsConfig                 *platform.DNSConfig
	selectedExitTunnelConfigs []platform.IPTunnelConfig
	forwardRuleConfigs        []platform.ForwardRuleConfig
	hostedExitTunnelConfigs   []platform.IPTunnelConfig
	natConfigs                []platform.NATConfig
	forwardingManaged         bool
}

func (r *Runner) persistedTunnelServiceSnapshot() *state.PersistedExitServiceSnapshot {
	if len(r.selectedExitTunnelConfigs) == 0 && len(r.forwardRuleConfigs) == 0 && len(r.hostedExitTunnelConfigs) == 0 && len(r.natConfigs) == 0 && !r.forwardingManaged {
		return nil
	}
	persisted := &state.PersistedExitServiceSnapshot{ForwardingManaged: r.forwardingManaged}
	if len(r.selectedExitTunnelConfigs) > 0 {
		persisted.SelectedExitTunnelConfigs = make([]state.PersistedIPTunnelConfig, 0, len(r.selectedExitTunnelConfigs))
		for _, cfg := range r.selectedExitTunnelConfigs {
			persisted.SelectedExitTunnelConfigs = append(persisted.SelectedExitTunnelConfigs, persistedIPTunnelConfig(cfg))
		}
	}
	if len(r.forwardRuleConfigs) > 0 {
		persisted.ForwardRuleConfigs = make([]state.PersistedForwardRuleConfig, 0, len(r.forwardRuleConfigs))
		for _, cfg := range r.forwardRuleConfigs {
			item := state.PersistedForwardRuleConfig{Enabled: cfg.Enabled, Inbound: cfg.Inbound, Outbound: cfg.Outbound}
			if cfg.SourceCIDR != nil {
				item.SourceCIDR = cfg.SourceCIDR.String()
			}
			persisted.ForwardRuleConfigs = append(persisted.ForwardRuleConfigs, item)
		}
	}
	if len(r.hostedExitTunnelConfigs) > 0 {
		persisted.HostedExitTunnelConfigs = make([]state.PersistedIPTunnelConfig, 0, len(r.hostedExitTunnelConfigs))
		for _, cfg := range r.hostedExitTunnelConfigs {
			persisted.HostedExitTunnelConfigs = append(persisted.HostedExitTunnelConfigs, persistedIPTunnelConfig(cfg))
		}
	}
	if len(r.natConfigs) > 0 {
		persisted.NATConfigs = make([]state.PersistedNATConfig, 0, len(r.natConfigs))
		for _, cfg := range r.natConfigs {
			item := state.PersistedNATConfig{Enabled: cfg.Enabled, Mode: string(cfg.Mode), Outbound: cfg.Outbound}
			if cfg.SourceCIDR != nil {
				item.SourceCIDR = cfg.SourceCIDR.String()
			}
			if cfg.ToSource != nil {
				item.ToSource = cfg.ToSource.String()
			}
			persisted.NATConfigs = append(persisted.NATConfigs, item)
		}
	}
	return persisted
}

func (r *Runner) persistedDNSConfig() *state.PersistedDNSConfig {
	if r.dnsConfig == nil {
		return nil
	}
	if r.dnsConfig.Mode == platform.DNSModeLocal && len(r.dnsConfig.Servers) == 0 {
		return nil
	}
	return &state.PersistedDNSConfig{Mode: string(r.dnsConfig.Mode), Servers: append([]string(nil), r.dnsConfig.Servers...)}
}

func (r *Runner) loadPersistedTunnelServiceSnapshot(snapshot *state.PersistedExitServiceSnapshot) error {
	return r.loadPersistedTunnelServiceSnapshotFromConfig(snapshot, nil)
}

func (r *Runner) loadPersistedTunnelServiceSnapshotFromConfig(snapshot *state.PersistedExitServiceSnapshot, cfgResp *model.ConfigResponse) error {
	r.selectedExitTunnelConfigs = nil
	r.forwardRuleConfigs = nil
	r.hostedExitTunnelConfigs = nil
	r.natConfigs = nil
	r.forwardingManaged = false
	if snapshot == nil {
		return nil
	}
	selectedTunnelConfigs, hostedTunnelConfigs, err := splitPersistedTunnelConfigs(snapshot, cfgResp)
	if err != nil {
		return err
	}
	if len(selectedTunnelConfigs) > 0 {
		r.selectedExitTunnelConfigs = make([]platform.IPTunnelConfig, 0, len(selectedTunnelConfigs))
		for _, cfg := range selectedTunnelConfigs {
			item, err := ipTunnelConfigFromPersisted(cfg)
			if err != nil {
				return err
			}
			r.selectedExitTunnelConfigs = append(r.selectedExitTunnelConfigs, item)
		}
	}
	if len(snapshot.ForwardRuleConfigs) > 0 {
		r.forwardRuleConfigs = make([]platform.ForwardRuleConfig, 0, len(snapshot.ForwardRuleConfigs))
		for _, cfg := range snapshot.ForwardRuleConfigs {
			item := platform.ForwardRuleConfig{Enabled: cfg.Enabled, Inbound: cfg.Inbound, Outbound: cfg.Outbound}
			if strings.TrimSpace(cfg.SourceCIDR) != "" {
				_, cidr, err := net.ParseCIDR(strings.TrimSpace(cfg.SourceCIDR))
				if err != nil {
					return fmt.Errorf("parse persisted forward source cidr %q: %w", cfg.SourceCIDR, err)
				}
				item.SourceCIDR = cidr
			}
			r.forwardRuleConfigs = append(r.forwardRuleConfigs, item)
		}
	}
	if len(hostedTunnelConfigs) > 0 {
		r.hostedExitTunnelConfigs = make([]platform.IPTunnelConfig, 0, len(hostedTunnelConfigs))
		for _, cfg := range hostedTunnelConfigs {
			item, err := ipTunnelConfigFromPersisted(cfg)
			if err != nil {
				return err
			}
			r.hostedExitTunnelConfigs = append(r.hostedExitTunnelConfigs, item)
		}
	}
	if len(snapshot.NATConfigs) > 0 {
		r.natConfigs = make([]platform.NATConfig, 0, len(snapshot.NATConfigs))
		for _, cfg := range snapshot.NATConfigs {
			item := platform.NATConfig{Enabled: cfg.Enabled, Mode: platform.NATMode(cfg.Mode), Outbound: cfg.Outbound}
			if strings.TrimSpace(cfg.SourceCIDR) != "" {
				_, cidr, err := net.ParseCIDR(strings.TrimSpace(cfg.SourceCIDR))
				if err != nil {
					return fmt.Errorf("parse persisted nat source cidr %q: %w", cfg.SourceCIDR, err)
				}
				item.SourceCIDR = cidr
			}
			if strings.TrimSpace(cfg.ToSource) != "" {
				item.ToSource = net.ParseIP(strings.TrimSpace(cfg.ToSource))
				if item.ToSource == nil {
					return fmt.Errorf("parse persisted nat to-source %q", cfg.ToSource)
				}
			}
			r.natConfigs = append(r.natConfigs, item)
		}
	}
	r.forwardingManaged = snapshot.ForwardingManaged
	return nil
}

func (r *Runner) loadPersistedDNSConfig(snapshot *state.PersistedDNSConfig) error {
	r.dnsConfig = nil
	if snapshot == nil {
		return nil
	}
	mode := platform.DNSMode(strings.TrimSpace(snapshot.Mode))
	if mode == "" {
		mode = platform.DNSModeLocal
	}
	r.dnsConfig = &platform.DNSConfig{Mode: mode, Servers: append([]string(nil), snapshot.Servers...)}
	return nil
}

func cloneDNSConfig(cfg *platform.DNSConfig) *platform.DNSConfig {
	if cfg == nil {
		return nil
	}
	return &platform.DNSConfig{Mode: cfg.Mode, Servers: append([]string(nil), cfg.Servers...)}
}

func sameDNSConfig(left, right *platform.DNSConfig) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Mode != right.Mode || len(left.Servers) != len(right.Servers) {
		return false
	}
	for index := range left.Servers {
		if left.Servers[index] != right.Servers[index] {
			return false
		}
	}
	return true
}

func dnsConfigFromConfig(cfgResp *model.ConfigResponse) *platform.DNSConfig {
	if cfgResp == nil {
		return nil
	}
	mode := platform.DNSMode(strings.TrimSpace(cfgResp.DNSMode))
	if mode == "" || mode == platform.DNSModeLocal {
		return nil
	}
	return &platform.DNSConfig{Mode: mode, Servers: append([]string(nil), cfgResp.DNSServers...)}
}

func (r *Runner) applyManagedDNS(ctx context.Context, cfgResp *model.ConfigResponse) error {
	desired := dnsConfigFromConfig(cfgResp)
	if sameDNSConfig(r.dnsConfig, desired) {
		return nil
	}
	if r.dnsConfig != nil {
		if err := r.network.RestoreDNS(ctx); err != nil {
			return err
		}
		r.dnsConfig = nil
	}
	if desired == nil {
		return nil
	}
	if err := r.network.ApplyDNS(ctx, *desired); err != nil {
		return err
	}
	r.dnsConfig = cloneDNSConfig(desired)
	return nil
}

func (r *Runner) restoreManagedDNS(ctx context.Context) error {
	if r.dnsConfig == nil {
		return nil
	}
	err := r.network.RestoreDNS(ctx)
	r.dnsConfig = nil
	return err
}

func cloneForwardRuleConfigs(configs []platform.ForwardRuleConfig) []platform.ForwardRuleConfig {
	if len(configs) == 0 {
		return nil
	}
	cloned := make([]platform.ForwardRuleConfig, 0, len(configs))
	for _, cfg := range configs {
		copyCfg := platform.ForwardRuleConfig{Enabled: cfg.Enabled, Inbound: cfg.Inbound, Outbound: cfg.Outbound}
		if cfg.SourceCIDR != nil {
			cidrCopy := *cfg.SourceCIDR
			cidrCopy.IP = append(net.IP(nil), cfg.SourceCIDR.IP...)
			copyCfg.SourceCIDR = &cidrCopy
		}
		cloned = append(cloned, copyCfg)
	}
	return cloned
}

func cloneIPTunnelConfigs(configs []platform.IPTunnelConfig) []platform.IPTunnelConfig {
	if len(configs) == 0 {
		return nil
	}
	cloned := make([]platform.IPTunnelConfig, 0, len(configs))
	for _, cfg := range configs {
		copyCfg := platform.IPTunnelConfig{Name: cfg.Name}
		if cfg.Local != nil {
			copyCfg.Local = append(net.IP(nil), cfg.Local...)
		}
		if cfg.Remote != nil {
			copyCfg.Remote = append(net.IP(nil), cfg.Remote...)
		}
		if cfg.AddressCIDR != nil {
			cidrCopy := *cfg.AddressCIDR
			cidrCopy.IP = append(net.IP(nil), cfg.AddressCIDR.IP...)
			copyCfg.AddressCIDR = &cidrCopy
		}
		cloned = append(cloned, copyCfg)
	}
	return cloned
}

func persistedIPTunnelConfig(cfg platform.IPTunnelConfig) state.PersistedIPTunnelConfig {
	item := state.PersistedIPTunnelConfig{Name: cfg.Name}
	if cfg.Local != nil {
		item.Local = cfg.Local.String()
	}
	if cfg.Remote != nil {
		item.Remote = cfg.Remote.String()
	}
	if cfg.AddressCIDR != nil {
		item.AddressCIDR = cfg.AddressCIDR.String()
	}
	return item
}

func ipTunnelConfigFromPersisted(cfg state.PersistedIPTunnelConfig) (platform.IPTunnelConfig, error) {
	item := platform.IPTunnelConfig{Name: cfg.Name}
	if strings.TrimSpace(cfg.Local) != "" {
		item.Local = net.ParseIP(strings.TrimSpace(cfg.Local))
		if item.Local == nil {
			return platform.IPTunnelConfig{}, fmt.Errorf("parse persisted tunnel local ip %q", cfg.Local)
		}
	}
	if strings.TrimSpace(cfg.Remote) != "" {
		item.Remote = net.ParseIP(strings.TrimSpace(cfg.Remote))
		if item.Remote == nil {
			return platform.IPTunnelConfig{}, fmt.Errorf("parse persisted tunnel remote ip %q", cfg.Remote)
		}
	}
	if strings.TrimSpace(cfg.AddressCIDR) != "" {
		ip, cidr, err := net.ParseCIDR(strings.TrimSpace(cfg.AddressCIDR))
		if err != nil {
			return platform.IPTunnelConfig{}, fmt.Errorf("parse persisted tunnel cidr %q: %w", cfg.AddressCIDR, err)
		}
		cidr.IP = ip
		item.AddressCIDR = cidr
	}
	return item, nil
}

func splitPersistedTunnelConfigs(snapshot *state.PersistedExitServiceSnapshot, cfgResp *model.ConfigResponse) ([]state.PersistedIPTunnelConfig, []state.PersistedIPTunnelConfig, error) {
	if snapshot == nil {
		return nil, nil, nil
	}
	if len(snapshot.SelectedExitTunnelConfigs) > 0 || len(snapshot.HostedExitTunnelConfigs) > 0 {
		return append([]state.PersistedIPTunnelConfig(nil), snapshot.SelectedExitTunnelConfigs...), append([]state.PersistedIPTunnelConfig(nil), snapshot.HostedExitTunnelConfigs...), nil
	}
	if len(snapshot.ExitTunnelConfigs) == 0 {
		return nil, nil, nil
	}
	selectedConfigs, _, _, err := selectedExitTunnelConfigsFromConfig(cfgResp)
	if err != nil {
		return nil, nil, err
	}
	selectedByName := make(map[string]struct{}, len(selectedConfigs))
	for _, cfg := range selectedConfigs {
		selectedByName[cfg.Name] = struct{}{}
	}
	selected := make([]state.PersistedIPTunnelConfig, 0)
	hosted := make([]state.PersistedIPTunnelConfig, 0, len(snapshot.ExitTunnelConfigs))
	for _, cfg := range snapshot.ExitTunnelConfigs {
		if _, ok := selectedByName[cfg.Name]; ok {
			selected = append(selected, cfg)
			continue
		}
		hosted = append(hosted, cfg)
	}
	return selected, hosted, nil
}

func cloneNATConfigs(configs []platform.NATConfig) []platform.NATConfig {
	if len(configs) == 0 {
		return nil
	}
	cloned := make([]platform.NATConfig, 0, len(configs))
	for _, cfg := range configs {
		copyCfg := platform.NATConfig{Enabled: cfg.Enabled, Mode: cfg.Mode, Outbound: cfg.Outbound}
		if cfg.SourceCIDR != nil {
			cidrCopy := *cfg.SourceCIDR
			cidrCopy.IP = append(net.IP(nil), cfg.SourceCIDR.IP...)
			copyCfg.SourceCIDR = &cidrCopy
		}
		if cfg.ToSource != nil {
			copyCfg.ToSource = append(net.IP(nil), cfg.ToSource...)
		}
		cloned = append(cloned, copyCfg)
	}
	return cloned
}

func (r *Runner) rollbackApplyConfig(ctx context.Context, previousRouteSnapshot route.Snapshot, previousTunnelState tunnelServiceSnapshot) error {
	var firstErr error
	if err := r.restoreManagedDNS(ctx); err != nil {
		firstErr = err
	}
	if previousTunnelState.dnsConfig != nil {
		if err := r.network.ApplyDNS(ctx, *previousTunnelState.dnsConfig); err != nil && firstErr == nil {
			firstErr = err
		} else {
			r.dnsConfig = cloneDNSConfig(previousTunnelState.dnsConfig)
		}
	}
	if err := r.rollbackTunnelServices(ctx, previousTunnelState); err != nil {
		if firstErr == nil {
			firstErr = err
		}
	}
	if err := r.routes.Restore(ctx, previousRouteSnapshot); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (r *Runner) rollbackTunnelServices(ctx context.Context, previous tunnelServiceSnapshot) error {
	var firstErr error
	currentForwardRules := cloneForwardRuleConfigs(r.forwardRuleConfigs)
	currentSelectedTunnels := cloneIPTunnelConfigs(r.selectedExitTunnelConfigs)
	currentHostedTunnels := cloneIPTunnelConfigs(r.hostedExitTunnelConfigs)
	currentNATs := cloneNATConfigs(r.natConfigs)
	if !sameNATConfigSets(currentNATs, previous.natConfigs) {
		for index := len(currentNATs) - 1; index >= 0; index-- {
			if err := r.network.RemoveNAT(ctx, currentNATs[index]); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameForwardRuleConfigSets(currentForwardRules, previous.forwardRuleConfigs) {
		for index := len(currentForwardRules) - 1; index >= 0; index-- {
			if err := r.network.RemoveForwardRules(ctx, currentForwardRules[index]); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameIPTunnelConfigSets(currentHostedTunnels, previous.hostedExitTunnelConfigs) {
		for index := len(currentHostedTunnels) - 1; index >= 0; index-- {
			if err := r.network.RemoveIPTunnel(ctx, currentHostedTunnels[index].Name); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameIPTunnelConfigSets(currentSelectedTunnels, previous.selectedExitTunnelConfigs) {
		for index := len(currentSelectedTunnels) - 1; index >= 0; index-- {
			if err := r.network.RemoveIPTunnel(ctx, currentSelectedTunnels[index].Name); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameIPTunnelConfigSets(previous.hostedExitTunnelConfigs, currentHostedTunnels) {
		for _, tunnelCfg := range previous.hostedExitTunnelConfigs {
			if err := r.network.EnsureIPTunnel(ctx, tunnelCfg); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameIPTunnelConfigSets(previous.selectedExitTunnelConfigs, currentSelectedTunnels) {
		for _, tunnelCfg := range previous.selectedExitTunnelConfigs {
			if err := r.network.EnsureIPTunnel(ctx, tunnelCfg); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameForwardRuleConfigSets(previous.forwardRuleConfigs, currentForwardRules) {
		for _, forwardCfg := range previous.forwardRuleConfigs {
			if err := r.network.ApplyForwardRules(ctx, forwardCfg); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !sameNATConfigSets(previous.natConfigs, currentNATs) {
		for _, natCfg := range previous.natConfigs {
			if err := r.network.ApplyNAT(ctx, natCfg); err != nil && firstErr == nil {
				firstErr = err
			}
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
	r.forwardRuleConfigs = cloneForwardRuleConfigs(previous.forwardRuleConfigs)
	r.selectedExitTunnelConfigs = cloneIPTunnelConfigs(previous.selectedExitTunnelConfigs)
	r.hostedExitTunnelConfigs = cloneIPTunnelConfigs(previous.hostedExitTunnelConfigs)
	r.natConfigs = cloneNATConfigs(previous.natConfigs)
	r.forwardingManaged = previous.forwardingManaged
	r.dnsConfig = cloneDNSConfig(previous.dnsConfig)
	return firstErr
}

func applyTunnelConfigs(ctx context.Context, network platform.NetworkManager, configs []platform.IPTunnelConfig) error {
	for _, tunnelCfg := range configs {
		if err := network.EnsureIPTunnel(ctx, tunnelCfg); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) applySelectedExitTunnels(ctx context.Context, configs []platform.IPTunnelConfig) error {
	current := cloneIPTunnelConfigs(r.selectedExitTunnelConfigs)
	if sameIPTunnelConfigSets(current, configs) {
		return nil
	}
	for index := len(current) - 1; index >= 0; index-- {
		if err := r.network.RemoveIPTunnel(ctx, current[index].Name); err != nil {
			return err
		}
	}
	r.selectedExitTunnelConfigs = nil
	if err := applyTunnelConfigs(ctx, r.network, configs); err != nil {
		if rollbackErr := applyTunnelConfigs(ctx, r.network, current); rollbackErr != nil {
			return fmt.Errorf("apply selected exit tunnels: %w (restore previous tunnels failed: %v)", err, rollbackErr)
		}
		r.selectedExitTunnelConfigs = cloneIPTunnelConfigs(current)
		return err
	}
	r.selectedExitTunnelConfigs = cloneIPTunnelConfigs(configs)
	return nil
}

func sameForwardRuleConfigSets(left, right []platform.ForwardRuleConfig) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].Enabled != right[index].Enabled || left[index].Inbound != right[index].Inbound || left[index].Outbound != right[index].Outbound {
			return false
		}
		if left[index].SourceCIDR == nil || right[index].SourceCIDR == nil {
			if left[index].SourceCIDR != right[index].SourceCIDR {
				return false
			}
			continue
		}
		if left[index].SourceCIDR.String() != right[index].SourceCIDR.String() {
			return false
		}
	}
	return true
}

func sameIPTunnelConfigSets(left, right []platform.IPTunnelConfig) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].Name != right[index].Name {
			return false
		}
		if !sameIPValues(left[index].Local, right[index].Local) || !sameIPValues(left[index].Remote, right[index].Remote) {
			return false
		}
		if left[index].AddressCIDR == nil || right[index].AddressCIDR == nil {
			if left[index].AddressCIDR != right[index].AddressCIDR {
				return false
			}
			continue
		}
		if left[index].AddressCIDR.String() != right[index].AddressCIDR.String() {
			return false
		}
	}
	return true
}

func sameIPValues(left, right net.IP) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(right)
}

func hostedExitTunnelConfigsFromConfig(cfgResp *model.ConfigResponse, routeInfo *platform.RouteInfo) ([]platform.IPTunnelConfig, []platform.ForwardRuleConfig, []platform.NATConfig, error) {
	if cfgResp == nil || len(cfgResp.HostedExitTunnels) == 0 {
		return nil, nil, nil, nil
	}
	localOuter := net.ParseIP(strings.TrimSpace(cfgResp.Self.VirtualIP))
	if localOuter == nil {
		return nil, nil, nil, fmt.Errorf("invalid self virtual ip %q", cfgResp.Self.VirtualIP)
	}
	configs := make([]platform.IPTunnelConfig, 0, len(cfgResp.HostedExitTunnels))
	forwardRules := make([]platform.ForwardRuleConfig, 0, len(cfgResp.HostedExitTunnels))
	natConfigs := make([]platform.NATConfig, 0, len(cfgResp.HostedExitTunnels))
	for _, tunnel := range cfgResp.HostedExitTunnels {
		if strings.TrimSpace(tunnel.InterfaceName) == "" || strings.TrimSpace(tunnel.PeerVirtualIP) == "" || strings.TrimSpace(tunnel.LocalTunnelCIDR) == "" {
			continue
		}
		remoteOuter := net.ParseIP(strings.TrimSpace(tunnel.PeerVirtualIP))
		if remoteOuter == nil {
			return nil, nil, nil, fmt.Errorf("invalid peer virtual ip %q", tunnel.PeerVirtualIP)
		}
		localIP, localNet, err := net.ParseCIDR(strings.TrimSpace(tunnel.LocalTunnelCIDR))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("parse hosted exit tunnel cidr %q: %w", tunnel.LocalTunnelCIDR, err)
		}
		localNet.IP = localIP
		configs = append(configs, platform.IPTunnelConfig{
			Name:        tunnel.InterfaceName,
			Local:       localOuter,
			Remote:      remoteOuter,
			AddressCIDR: localNet,
		})
		sourceCIDR := localNet
		if len(tunnel.ClientCIDRs) > 0 {
			_, sourceCIDR, err = net.ParseCIDR(strings.TrimSpace(tunnel.ClientCIDRs[0]))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("parse hosted exit tunnel client cidr %q: %w", tunnel.ClientCIDRs[0], err)
			}
		}
		forwardRules = append(forwardRules, platform.ForwardRuleConfig{Enabled: true, Inbound: tunnel.InterfaceName, Outbound: routeInfo.Interface, SourceCIDR: sourceCIDR})
		natCfg := buildExitNATConfig(routeInfo, sourceCIDR)
		natConfigs = append(natConfigs, *natCfg)
	}
	return configs, forwardRules, natConfigs, nil
}

func selectedExitTunnelConfigsFromConfig(cfgResp *model.ConfigResponse) ([]platform.IPTunnelConfig, string, net.IP, error) {
	if cfgResp == nil || cfgResp.SelectedExitTunnel == nil {
		return nil, "", nil, nil
	}
	tunnel := cfgResp.SelectedExitTunnel
	if strings.TrimSpace(tunnel.InterfaceName) == "" || strings.TrimSpace(tunnel.PeerVirtualIP) == "" || strings.TrimSpace(tunnel.LocalTunnelCIDR) == "" {
		return nil, "", nil, nil
	}
	localOuter := net.ParseIP(strings.TrimSpace(cfgResp.Self.VirtualIP))
	if localOuter == nil {
		return nil, "", nil, fmt.Errorf("invalid self virtual ip %q", cfgResp.Self.VirtualIP)
	}
	remoteOuter := net.ParseIP(strings.TrimSpace(tunnel.PeerVirtualIP))
	if remoteOuter == nil {
		return nil, "", nil, fmt.Errorf("invalid selected exit peer virtual ip %q", tunnel.PeerVirtualIP)
	}
	localIP, localNet, err := net.ParseCIDR(strings.TrimSpace(tunnel.LocalTunnelCIDR))
	if err != nil {
		return nil, "", nil, fmt.Errorf("parse selected exit tunnel cidr %q: %w", tunnel.LocalTunnelCIDR, err)
	}
	localNet.IP = localIP
	peerIP, _, err := net.ParseCIDR(strings.TrimSpace(tunnel.PeerTunnelCIDR))
	if err != nil {
		return nil, "", nil, fmt.Errorf("parse selected exit peer cidr %q: %w", tunnel.PeerTunnelCIDR, err)
	}
	return []platform.IPTunnelConfig{{
		Name:        tunnel.InterfaceName,
		Local:       localOuter,
		Remote:      remoteOuter,
		AddressCIDR: localNet,
	}}, tunnel.InterfaceName, peerIP, nil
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

func sameNATConfigSets(left, right []platform.NATConfig) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if !sameNATConfig(&left[index], &right[index]) {
			return false
		}
	}
	return true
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

func collectOverlayAllowedIPs(routes []model.RouteSpec) []string {
	return collectAllowedIPs(routes)
}

func mergeOverlayPeers(basePeers []wg.PeerConfig) []wg.PeerConfig {
	return compactPeerConfigs(basePeers)
}

func compactPeerConfigs(peers []wg.PeerConfig) []wg.PeerConfig {
	if len(peers) == 0 {
		return nil
	}
	compact := make([]wg.PeerConfig, 0, len(peers))
	for _, peer := range peers {
		if strings.TrimSpace(peer.PublicKey) == "" || len(peer.AllowedIPs) == 0 {
			continue
		}
		copyPeer := wg.PeerConfig{
			PublicKey:           peer.PublicKey,
			Endpoint:            peer.Endpoint,
			PersistentKeepalive: peer.PersistentKeepalive,
			AllowedIPs:          append([]string(nil), peer.AllowedIPs...),
		}
		compact = append(compact, copyPeer)
	}
	if len(compact) == 0 {
		return nil
	}
	return compact
}

func wireGuardPeersFromConfig(cfgResp *model.ConfigResponse) []wg.PeerConfig {
	if cfgResp == nil {
		return nil
	}
	if cfgResp.OverlayWireGuard != nil {
		peers := mergeOverlayPeers(peerConfigsFromModel(cfgResp.OverlayWireGuard.Peers))
		if len(peers) > 0 {
			return peers
		}
	}
	if len(cfgResp.WireGuardPeers) > 0 {
		peers := mergeOverlayPeers(peerConfigsFromModel(cfgResp.WireGuardPeers))
		return peers
	}
	if strings.TrimSpace(cfgResp.Relay.PublicKey) == "" {
		return nil
	}
	peers := []wg.PeerConfig{{
		PublicKey:           cfgResp.Relay.PublicKey,
		Endpoint:            cfgResp.Relay.Endpoint,
		AllowedIPs:          collectOverlayAllowedIPs(cfgResp.Routes),
		PersistentKeepalive: 25,
	}}
	return mergeOverlayPeers(peers)
}

func wireGuardConfigFromControl(privateKey string, cfgResp *model.ConfigResponse) (wg.Config, bool) {
	if cfgResp == nil {
		return wg.Config{}, false
	}
	if cfgResp.OverlayWireGuard != nil {
		interfaceName := strings.TrimSpace(cfgResp.OverlayWireGuard.InterfaceName)
		if interfaceName == "" {
			interfaceName = defaultInterfaceName
		}
		peers := mergeOverlayPeers(peerConfigsFromModel(cfgResp.OverlayWireGuard.Peers))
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
		peers := mergeOverlayPeers(peerConfigsFromModel(cfgResp.WireGuard.Peers))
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
