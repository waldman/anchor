package hostkey

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultPath(t *testing.T) {
	if DefaultPath != "/etc/anchor/host.key" {
		t.Errorf("DefaultPath = %q, spec 12 fixes it at /etc/anchor/host.key", DefaultPath)
	}
}

func TestLoadOrCreate_CreatesKeyAndDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "anchor", "host.key")

	k, created, err := LoadOrCreate(path)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if !created {
		t.Error("created = false for a missing key file")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("key file not written: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Errorf("mode = %o, want 0600", mode)
	}

	data, _ := os.ReadFile(path)
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("want a PKCS#8 PEM block (BEGIN PRIVATE KEY), got:\n%s", data)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("not PKCS#8: %v", err)
	}
	priv, ok := parsed.(*ecdh.PrivateKey)
	if !ok || priv.Curve() != ecdh.X25519() {
		t.Fatalf("want an X25519 key, got %T", parsed)
	}
	if got := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()); got != k.PublicKey() {
		t.Errorf("PublicKey() = %q, file holds %q", k.PublicKey(), got)
	}
}

func TestLoadOrCreate_KeepsExistingKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	first, _, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)

	second, created, err := LoadOrCreate(path)
	if err != nil {
		t.Fatalf("second LoadOrCreate: %v", err)
	}
	if created {
		t.Error("created = true for a key that already exists")
	}
	if second.PublicKey() != first.PublicKey() {
		t.Error("an existing key was replaced")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Error("the key file was rewritten")
	}
}

func TestLoadOrCreate_InvalidKeyIsAnErrorAndUntouched(t *testing.T) {
	ed, err := x509.MarshalPKCS8PrivateKey(ed25519.NewKeyFromSeed(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"garbage":        []byte("not a key\n"),
		"empty":          {},
		"wrong PEM type": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2, 3}}),
		"not X25519":     pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ed}),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "host.key")
			if err := os.WriteFile(path, content, 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LoadOrCreate(path); err == nil {
				t.Fatal("want an error for an invalid key file")
			}
			after, _ := os.ReadFile(path)
			if string(after) != string(content) {
				t.Error("an invalid key file must never be replaced")
			}
		})
	}
}

func TestLoadOrCreate_UnreadableKeyIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	path := filepath.Join(t.TempDir(), "host.key")
	if _, _, err := LoadOrCreate(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreate(path); err == nil {
		t.Fatal("want an error for an unreadable key file")
	}
}

func TestLoad_MissingKeyIsNotExist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	_, err := Load(path)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load on a missing file: err = %v, want os.ErrNotExist", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("Load must never create the key (--dry uses it)")
	}
}

func TestLoad_ReadsExistingKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	created, _, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	k, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if k.PublicKey() != created.PublicKey() {
		t.Error("Load returned a different key")
	}
}

func TestPublicKeyAndID(t *testing.T) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}

	k, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	raw := priv.PublicKey().Bytes()
	if want := base64.StdEncoding.EncodeToString(raw); k.PublicKey() != want {
		t.Errorf("PublicKey() = %q, want standard base64 of the 32 raw bytes %q", k.PublicKey(), want)
	}
	if !strings.HasSuffix(k.PublicKey(), "=") {
		t.Errorf("PublicKey() = %q, want padded base64", k.PublicKey())
	}
	sum := sha256.Sum256(raw)
	if want := hex.EncodeToString(sum[:]); k.ID() != want {
		t.Errorf("ID() = %q, want the full hex SHA-256 of the raw public key %q (spec 13)", k.ID(), want)
	}
	if len(k.ID()) != 64 || strings.ToLower(k.ID()) != k.ID() {
		t.Errorf("ID() = %q, want 64 lowercase hex characters", k.ID())
	}
}

func TestID_StableAcrossLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	created, _, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ID() != created.ID() {
		t.Errorf("ID changed between loads: %q then %q; the id follows the key", created.ID(), loaded.ID())
	}

	other, _, err := LoadOrCreate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	if other.ID() == created.ID() {
		t.Error("two new keys gave the same id")
	}
}
