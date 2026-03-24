//go:build linux

package server

import (
	"fmt"
	"hash/fnv"
	"strings"
)

func (i *ExitRelayInstance) PrepareRuntime() error {
	if i == nil {
		return nil
	}
	if i.Phase == "" || i.Phase == "planned" {
		i.Phase = "runtime-prepared"
	}
	return nil
}

func (i *ExitRelayInstance) CloseRuntime() error {
	if i == nil {
		return nil
	}
	if i.Phase != "error" {
		i.Phase = "planned"
	}
	return nil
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
