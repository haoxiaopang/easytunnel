package agent

import (
	"context"
	"log"
	"net"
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
	cfg      *config.ClientConfig
	store    *state.Store
	client   *controlclient.Client
	network  platform.NetworkManager
	routes   *route.Manager
	wgDevice *wg.Device
	state    State
	lastConf *model.ConfigResponse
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
	if err := r.network.Initialize(ctx); err != nil {
		return err
	}
	defer func() {
		if err := r.network.Close(); err != nil {
			log.Printf("close network manager: %v", err)
		}
	}()

	localState, err := r.store.Load()
	if err != nil {
		return err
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
		r.lastConf = configResp
		if err := r.applyConfig(ctx, privateKey, configResp); err != nil {
			log.Printf("apply initial config failed: %v", err)
		}
		localState.LastAppliedConfigVersion = configResp.Version
		localState.SelectedExitNodeID = configResp.SelectedExitNodeID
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
			if r.wgDevice != nil {
				if err := r.wgDevice.Close(); err != nil {
					log.Printf("close wireguard device: %v", err)
				}
			}
			log.Printf("agent shutting down")
			return nil
		case <-ticker.C:
			hbResp, err := r.client.Heartbeat(ctx, model.HeartbeatRequest{
				Status:             string(model.StatusHealthy),
				LastConfigVersion:  localState.LastAppliedConfigVersion,
				TunnelReady:        false,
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
					r.lastConf = cfgResp
					if err := r.applyConfig(ctx, privateKey, cfgResp); err != nil {
						log.Printf("apply config failed: %v", err)
					}
					localState.LastAppliedConfigVersion = cfgResp.Version
					localState.SelectedExitNodeID = cfgResp.SelectedExitNodeID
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
	if cfgResp.Relay.PublicKey == "" {
		log.Printf("relay public key is empty, skip dataplane apply and stay in control-plane-only mode")
		return nil
	}

	peer := wg.PeerConfig{
		PublicKey:           cfgResp.Relay.PublicKey,
		Endpoint:            cfgResp.Relay.Endpoint,
		AllowedIPs:          collectAllowedIPs(cfgResp.Routes),
		PersistentKeepalive: 25,
	}

	if r.wgDevice == nil {
		device, err := wg.New(wg.Config{
			InterfaceName: defaultInterfaceName,
			PrivateKey:    privateKey,
			Peers:         []wg.PeerConfig{peer},
		})
		if err != nil {
			return err
		}
		r.wgDevice = device
	} else {
		if err := r.wgDevice.ApplyConfig(wg.Config{
			InterfaceName: defaultInterfaceName,
			PrivateKey:    privateKey,
			Peers:         []wg.PeerConfig{peer},
		}); err != nil {
			return err
		}
	}

	vpnIP := net.ParseIP(cfgResp.Self.VirtualIP)
	if vpnIP == nil {
		return nil
	}
	if err := r.network.SetInterfaceAddress(ctx, defaultInterfaceName, vpnIP, 24); err != nil {
		return err
	}
	if err := r.routes.Apply(ctx, cfgResp.Routes); err != nil {
		return err
	}
	return nil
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
