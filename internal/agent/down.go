package agent

import (
	"context"
	"fmt"
	"log"
	"time"

	"easytunnel/internal/state"
)

func (r *Runner) Down(ctx context.Context) error {
	if r == nil {
		return fmt.Errorf("agent runner is nil")
	}
	r.state = StateShuttingDown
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
	r.lastConf = localState.LastReceivedConfig
	if err := r.routes.PrepareRecovery(localState.RouteSnapshot); err != nil {
		return fmt.Errorf("prepare route recovery: %w", err)
	}
	if err := r.loadPersistedTunnelServiceSnapshotFromConfig(localState.ExitServiceSnapshot, localState.LastReceivedConfig); err != nil {
		return fmt.Errorf("prepare tunnel service recovery: %w", err)
	}
	if err := r.loadPersistedDNSConfig(localState.DNSSnapshot); err != nil {
		return fmt.Errorf("prepare dns recovery: %w", err)
	}

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	unregisterSucceeded := false
	if localState.NodeID != "" {
		unregisterCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := r.unregisterNode(unregisterCtx, localState); err != nil {
			recordErr(fmt.Errorf("unregister node: %w", err))
		} else {
			unregisterSucceeded = true
			clearRegistrationState(localState)
		}
	}

	recordErr(cleanupLocalRuntime(r, ctx, localState))
	if err := persistRuntimeState(r.store, localState, r); err != nil {
		recordErr(fmt.Errorf("save local state after cleanup: %w", err))
	}
	if unregisterSucceeded {
		log.Printf("agent down completed: registration cleared and local runtime cleaned")
	} else {
		log.Printf("agent down completed: local runtime cleaned")
	}
	return firstErr
}

func cleanupLocalRuntime(r *Runner, ctx context.Context, localState *state.LocalState) error {
	if r == nil {
		return nil
	}
	if err := r.cleanupRuntime(ctx, localState, false); err != nil {
		return fmt.Errorf("cleanup runtime: %w", err)
	}
	return nil
}
