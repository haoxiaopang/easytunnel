//go:build !linux

package server

import (
	"context"
	"fmt"

	"easytunnel/internal/config"
)

type RelayManager struct{}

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
