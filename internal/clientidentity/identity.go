// Package clientidentity manages the client's signing key independently of
// the stable client ID used for file synchronization.
package clientidentity

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/adrg/xdg"
)

// Load opens an explicitly provisioned key or initializes the default key.
// An invalid or missing explicit key must never select a different identity.
func Load() (*mldsa.PrivateKey, error) {
	if path, ok := os.LookupEnv("DAGGER_IDENTITY"); ok {
		// Do not print key material in a path error if CI supplied inline PEM.
		if path == "" || strings.ContainsAny(path, "\r\n") || strings.Contains(path, "-----BEGIN ") {
			return nil, errors.New("DAGGER_IDENTITY must name a private key file")
		}
		key, err := readKey(path)
		if err != nil {
			return nil, fmt.Errorf("read DAGGER_IDENTITY: %w", err)
		}
		return key, nil
	}
	if !filepath.IsAbs(xdg.StateHome) {
		return nil, errors.New("cannot locate the user state directory")
	}
	return loadOrCreate(filepath.Join(xdg.StateHome, "dagger", "identity"))
}

// Fingerprint hashes the public key's DER SubjectPublicKeyInfo, which
// includes the algorithm identifier. The encoding is safe in URLs.
func Fingerprint(pub *mldsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func loadOrCreate(path string) (*mldsa.PrivateKey, error) {
	key, err := readKey(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	key, err = mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}

	// Publish a complete, owner-only file without replacing another client's
	// key. Concurrent callers must all return the winning key.
	tmp, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	err = pem.Encode(tmp, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := errors.Join(err, tmp.Close()); err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return readKey(path)
}

func readKey(path string) (*mldsa.PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular key file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("identity file changed while opening %s", path)
	}
	if runtime.GOOS != "windows" && opened.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("restrict access to %s to the owner (chmod 600)", path)
	}
	const maxSize = 4096
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("expected one ML-DSA-44 private key in seed-only PKCS#8 PEM format in %s", path)
	if len(data) > maxSize {
		return nil, invalid
	}
	data = bytes.TrimSpace(data)
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 ||
		!bytes.HasPrefix(data, []byte("-----BEGIN PRIVATE KEY-----")) || bytes.Count(data, []byte("-----BEGIN ")) != 1 {
		return nil, invalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, invalid
	}
	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != mldsa.MLDSA44() {
		return nil, invalid
	}
	return key, nil
}
