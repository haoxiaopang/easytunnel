package wgkey

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Pair struct {
	Private string
	Public  string
}

func EnsurePrivateKey(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("read private key: %w", err)
	}

	curve := ecdh.X25519()
	privateKey, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate private key: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(privateKey.Bytes())

	dir := filepath.Dir(path)
	if dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("create private key dir: %w", err)
		}
	}
	if err := os.WriteFile(path, []byte(encoded+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write private key: %w", err)
	}
	return encoded, nil
}

func PublicFromPrivate(private string) (string, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(private))
	if err != nil {
		return "", fmt.Errorf("decode private key: %w", err)
	}
	curve := ecdh.X25519()
	privateKey, err := curve.NewPrivateKey(decoded)
	if err != nil {
		return "", fmt.Errorf("create private key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()), nil
}