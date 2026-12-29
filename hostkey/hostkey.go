// Package hostkey holds the host's X25519 key pair (specs/12_host_key.md).
package hostkey

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultPath is where the daemon keeps the host key. It is fixed.
const DefaultPath = "/etc/anchor/host.key"

// Key is the host's X25519 key pair.
type Key struct {
	priv *ecdh.PrivateKey
}

// Load reads the key at path. A missing file is an error wrapping
// os.ErrNotExist; Load never creates one.
func Load(path string) (*Key, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read host key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("host key %s: not a PKCS#8 PEM private key", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("host key %s: %w", path, err)
	}
	priv, ok := parsed.(*ecdh.PrivateKey)
	if !ok || priv.Curve() != ecdh.X25519() {
		return nil, fmt.Errorf("host key %s: not an X25519 key", path)
	}
	return &Key{priv: priv}, nil
}

// LoadOrCreate reads the key at path, or creates one when the file is
// missing. created reports whether it did. A key file that exists but cannot
// be read or parsed is an error and is left untouched.
func LoadOrCreate(path string) (k *Key, created bool, err error) {
	k, err = Load(path)
	if err == nil {
		return k, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	k, err = create(path)
	if err != nil {
		return nil, false, err
	}
	return k, true, nil
}

// create writes a new key to path through a temporary file, so a crash never
// leaves a half-written key behind.
func create(path string) (*Key, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate host key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("encode host key: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".host.key-*")
	if err != nil {
		return nil, fmt.Errorf("write host key: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write host key: %w", err)
	}
	if err := pem.Encode(tmp, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write host key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("write host key: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return nil, fmt.Errorf("write host key: %w", err)
	}
	return &Key{priv: priv}, nil
}

// PublicKey is the 32-byte raw public key, standard base64 with padding: the
// public_key field of the state record.
func (k *Key) PublicKey() string {
	return base64.StdEncoding.EncodeToString(k.priv.PublicKey().Bytes())
}

// ID is the host's id: the SHA-256 of the raw public key, 64 lowercase hex
// characters (specs/13_host_identity.md).
func (k *Key) ID() string {
	sum := sha256.Sum256(k.priv.PublicKey().Bytes())
	return hex.EncodeToString(sum[:])
}
