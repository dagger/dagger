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

// DefaultPath and ConfiguredPath let file sync reserve both names without
// reading (or creating) a key.
func DefaultPath() string {
	if !filepath.IsAbs(xdg.StateHome) {
		return ""
	}
	return filepath.Join(xdg.StateHome, "dagger", "identity")
}

func ConfiguredPath() (string, bool) {
	path, ok := os.LookupEnv("DAGGER_IDENTITY")
	if path == "" || strings.ContainsAny(path, "\r\n") || strings.Contains(path, "-----BEGIN ") {
		return "", ok
	}
	return path, ok
}

// Load opens an explicitly provisioned key or initializes the default key.
func Load() (*mldsa.PrivateKey, error) {
	if path, ok := ConfiguredPath(); ok {
		return loadConfigured(path)
	}
	path := DefaultPath()
	if path == "" {
		return nil, errors.New("cannot locate the user state directory")
	}
	return loadOrCreate(path)
}

// A CI variable can contain an inline secret by mistake. Never include its
// value in an error, including errors returned by the operating system.
func loadConfigured(path string) (*mldsa.PrivateKey, error) {
	if path == "" {
		return nil, errors.New("DAGGER_IDENTITY must name a private key file")
	}
	key, err := readKey(path, true)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("read DAGGER_IDENTITY: %w", err)
	}
	return key, nil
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
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	key, err := readDefault(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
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
	return readDefault(path)
}

func readDefault(path string) (*mldsa.PrivateKey, error) {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if !dir.IsDir() || !ownedByUser(dir) || (runtime.GOOS != "windows" && dir.Mode().Perm()&0022 != 0) {
		return nil, errors.New("identity directory must be owned by the current user, writable only by the owner and not a symlink")
	}
	return readKey(path, false)
}

func readKey(path string, mounted bool) (*mldsa.PrivateKey, error) {
	// Explicitly provisioned secrets can be mounted via symlinks.
	stat := os.Lstat
	if mounted {
		stat = os.Stat
	}
	info, err := stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular identity file")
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
		return nil, errors.New("identity file changed while opening")
	}
	if !mounted && !ownedByUser(opened) {
		return nil, errors.New("identity must be owned by the current user")
	}
	if runtime.GOOS != "windows" && opened.Mode().Perm()&0077 != 0 {
		return nil, errors.New("restrict access to the identity file to the owner (chmod 600)")
	}
	const maxSize = 4096
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	invalid := errors.New("expected one ML-DSA-44 private key in seed-only PKCS#8 PEM format")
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

// ValidFingerprint accepts only the canonical encoding printed by dagger identity.
func ValidFingerprint(id string) bool {
	s, ok := strings.CutPrefix(id, "sha256:")
	if !ok || len(s) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == sha256.Size
}
