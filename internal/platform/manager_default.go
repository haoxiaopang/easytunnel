//go:build !linux

package platform

func NewNetworkManager(string) NetworkManager {
	return StubManager{}
}
