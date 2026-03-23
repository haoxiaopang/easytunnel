//go:build !linux

package server

import (
	"context"
	"fmt"

	"easytunnel/internal/config"
	"easytunnel/internal/model"
)

type RelayManager struct{}

type RelayStatus struct {
	Mode              string `json:"mode"`
	Reason            string `json:"reason,omitempty"`
	AppliedPeerCount  int    `json:"applied_peer_count"`
	AppliedRouteCount int    `json:"applied_exit_route_count"`
	ForwardingManaged bool   `json:"forwarding_managed"`
}

func NewRelayManager(_ *config.ServerConfig, _ *Store, _ string) (*RelayManager, error) {
	return nil, fmt.Errorf("relay manager is only supported on linux")
}

func (m *RelayManager) Start(context.Context) error {
	return fmt.Errorf("relay manager is only supported on linux")
}

func (m *RelayManager) Sync(context.Context) error {
	return fmt.Errorf("relay manager is only supported on linux")
}

func (m *RelayManager) Close() error {
	return nil
}

func (m *RelayManager) Status() RelayStatus {
	return RelayStatus{Mode: "unsupported", Reason: "relay manager is only supported on linux"}
}

func (m *RelayManager) EnrichConfigSnapshot(_ string, snapshot *model.ConfigResponse) error {
	_ = snapshot
	return nil
}
