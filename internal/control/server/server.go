package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
	"easytunnel/internal/wgkey"

	_ "modernc.org/sqlite"
)

type Server struct {
	cfg        *config.ServerConfig
	store      *Store
	relay      *RelayManager
	httpServer *http.Server
}

func New(cfg *config.ServerConfig) (*Server, error) {
	privateKey, err := wgkey.EnsurePrivateKey(cfg.RelayPrivateKeyPath)
	if err != nil {
		return nil, fmt.Errorf("ensure relay private key: %w", err)
	}
	publicKey, err := wgkey.PublicFromPrivate(privateKey)
	if err != nil {
		return nil, fmt.Errorf("derive relay public key: %w", err)
	}
	if cfg.RelayPublicKey == "" {
		cfg.RelayPublicKey = publicKey
	} else if cfg.RelayPublicKey != publicKey {
		return nil, fmt.Errorf("relay_public_key does not match %s", cfg.RelayPrivateKeyPath)
	}

	store, err := OpenStore(cfg)
	if err != nil {
		return nil, err
	}
	relay, err := NewRelayManager(cfg, store, privateKey)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	srv := &Server{cfg: cfg, store: store, relay: relay}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", srv.handleHealth)
	mux.HandleFunc("/api/v1/auth/register", srv.handleRegister)
	mux.HandleFunc("/api/v1/nodes/", srv.handleNodes)
	mux.HandleFunc("/api/v1/config/current", srv.handleCurrentConfig)
	mux.HandleFunc("/api/v1/exit-node/select", srv.handleExitSelection)

	srv.httpServer = &http.Server{
		Addr:    cfg.ListenAddress,
		Handler: loggingMiddleware(mux),
	}

	return srv, nil
}

func (s *Server) Run(ctx context.Context) error {
	if s.relay != nil {
		if err := s.relay.Start(ctx); err != nil {
			return err
		}
	}
	pruneTicker := time.NewTicker(s.pruneInterval())
	defer pruneTicker.Stop()

	errCh := make(chan error, 1)
	go func() {
		if err := s.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	for {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := s.httpServer.Shutdown(shutdownCtx)
			if closeErr := s.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
			return err
		case <-pruneTicker.C:
			removed, err := s.store.PruneExpiredNodes()
			if err != nil {
				log.Printf("prune expired nodes: %v", err)
				continue
			}
			if removed > 0 && s.relay != nil {
				if err := s.relay.Sync(context.Background()); err != nil {
					log.Printf("relay sync after pruning expired nodes: %v", err)
				}
			}
		case err := <-errCh:
			if closeErr := s.Close(); closeErr != nil {
				log.Printf("close server resources: %v", closeErr)
			}
			return err
		}
	}
}

func (s *Server) pruneInterval() time.Duration {
	interval := s.cfg.HeartbeatTimeout / 2
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if interval > time.Minute {
		interval = time.Minute
	}
	return interval
}

func (s *Server) Close() error {
	var firstErr error
	if s.relay != nil {
		closeErr := s.relay.Close()
		if closeErr != nil {
			firstErr = closeErr
		}
	}
	if s.store != nil {
		if err := s.store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	payload := map[string]any{"status": "ok"}
	if s.relay != nil {
		payload["relay"] = s.relay.Status()
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req model.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("decode request: %v", err))
		return
	}

	resp, err := s.store.RegisterNode(req)
	if err != nil {
		status := statusCodeForControlError(err)
		writeError(w, status, err.Error())
		return
	}

	resp.HeartbeatMillis = s.cfg.HeartbeatInterval.Milliseconds()
	if s.relay != nil {
		if err := s.relay.Sync(r.Context()); err != nil {
			writeError(w, statusCodeForControlError(err), err.Error())
			return
		}
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 1 && r.Method == http.MethodDelete {
		nodeID := parts[0]
		if err := s.authenticate(r, nodeID); err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		removed, err := s.store.UnregisterNode(nodeID)
		if err != nil {
			writeError(w, statusCodeForControlError(err), err.Error())
			return
		}
		if removed && s.relay != nil {
			if err := s.relay.Sync(r.Context()); err != nil {
				writeError(w, statusCodeForControlError(err), err.Error())
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(parts) != 2 || parts[1] != "heartbeat" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	nodeID := parts[0]
	if err := s.authenticate(r, nodeID); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var req model.HeartbeatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("decode request: %v", err))
		return
	}

	resp, err := s.store.UpdateHeartbeat(nodeID, req)
	if err != nil {
		writeError(w, statusCodeForControlError(err), err.Error())
		return
	}
	resp.NextHeartbeatMillis = s.cfg.HeartbeatInterval.Milliseconds()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCurrentConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	nodeID := r.Header.Get("X-Node-ID")
	if err := s.authenticate(r, nodeID); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	version, _ := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	configSnapshot, changed, err := s.store.CurrentConfig(nodeID, version)
	if err != nil {
		status := statusCodeForControlError(err)
		writeError(w, status, err.Error())
		return
	}
	if !changed {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if s.relay != nil {
		if err := s.relay.EnrichConfigSnapshot(nodeID, configSnapshot); err != nil {
			writeError(w, statusCodeForControlError(err), err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, configSnapshot)
}

func (s *Server) handleExitSelection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	nodeID := r.Header.Get("X-Node-ID")
	if err := s.authenticate(r, nodeID); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var req model.ExitNodeSelectionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("decode request: %v", err))
		return
	}

	resp, err := s.store.SetExitNode(nodeID, req)
	if err != nil {
		status := statusCodeForControlError(err)
		writeError(w, status, err.Error())
		return
	}
	if s.relay != nil {
		if err := s.relay.Sync(r.Context()); err != nil {
			writeError(w, statusCodeForControlError(err), err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func statusCodeForControlError(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, ErrExitNodeNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrNodeAlreadyExists):
		return http.StatusConflict
	case errors.Is(err, ErrInvalidBootstrapToken), errors.Is(err, ErrInvalidRole), errors.Is(err, ErrInvalidPlatform), errors.Is(err, ErrUnsupportedPlatformRole):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func (s *Server) authenticate(r *http.Request, nodeID string) error {
	if nodeID == "" {
		return fmt.Errorf("missing node id")
	}
	token := r.Header.Get("X-Node-Token")
	if token == "" {
		return fmt.Errorf("missing node token")
	}
	if ok, err := s.store.AuthenticateNode(nodeID, token); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("invalid node credentials")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteIP, _, _ := net.SplitHostPort(r.RemoteAddr)
		if remoteIP == "" {
			remoteIP = r.RemoteAddr
		}
		log.Printf("%s %s from %s", r.Method, r.URL.Path, remoteIP)
		next.ServeHTTP(w, r)
	})
}
