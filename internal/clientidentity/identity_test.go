package clientidentity

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConcurrentFirstUse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dagger")
	path := filepath.Join(dir, "identity")
	const clients = 16
	keys := make([]*mldsa.PrivateKey, clients)
	errs := make([]error, clients)
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := range clients {
		group.Go(func() { <-start; keys[i], errs[i] = loadOrCreate(path) })
	}
	close(start)
	group.Wait()
	saved, err := readDefault(path)
	require.NoError(t, err)
	for i, key := range keys {
		require.NoError(t, errs[i])
		require.True(t, saved.Equal(key))
	}
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, fs.FileMode(0600), info.Mode().Perm())
	}
}

func TestProvisionedIdentity(t *testing.T) {
	dir := t.TempDir()
	provisioned := filepath.Join(dir, "ci.pem")
	key, err := loadOrCreate(provisioned)
	require.NoError(t, err)
	t.Setenv("DAGGER_IDENTITY", provisioned)
	restored, err := Load()
	require.NoError(t, err)
	message := []byte("test")
	signature, err := restored.Sign(nil, message, nil)
	require.NoError(t, err)
	require.NoError(t, mldsa.Verify(key.PublicKey(), message, signature, nil))
	fp, err := Fingerprint(restored.PublicKey())
	require.NoError(t, err)
	require.Regexp(t, "^sha256:[A-Za-z0-9_-]{43}$", fp)
	other, err := loadOrCreate(filepath.Join(dir, "other"))
	require.NoError(t, err)
	otherFP, err := Fingerprint(other.PublicKey())
	require.NoError(t, err)
	require.NotEqual(t, fp, otherFP)
}

func TestExplicitIdentityMustExist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	for _, value := range []string{"", path, filepath.Dir(path)} {
		t.Setenv("DAGGER_IDENTITY", value)
		_, err := Load()
		require.ErrorContains(t, err, "DAGGER_IDENTITY")
	}
	require.NoFileExists(t, path)
	t.Setenv("DAGGER_IDENTITY", "-----BEGIN PRIVATE KEY-----\nsecret text\n-----END PRIVATE KEY-----")
	_, err := Load()
	require.ErrorContains(t, err, "DAGGER_IDENTITY")
	require.NotContains(t, err.Error(), "secret text")
}

func TestInvalidIdentityIsNeverReplaced(t *testing.T) {
	wrong, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(wrong)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "identity")
	key, err := loadOrCreate(path)
	require.NoError(t, err)
	valid, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, data := range [][]byte{
		nil, []byte("secret text"), []byte(strings.Repeat("x", 4097)),
		append(valid, valid...), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
	} {
		require.NoError(t, os.WriteFile(path, data, 0600))
		_, err := loadOrCreate(path)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret text")
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, string(data), string(after))
	}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.WriteFile(path, valid, 0600))
		require.NoError(t, os.Chmod(path, 0644))
		_, err := loadOrCreate(path)
		require.ErrorContains(t, err, "chmod 600")
		require.NoError(t, os.Chmod(path, 0400))
		saved, err := loadOrCreate(path)
		require.NoError(t, err)
		require.True(t, key.Equal(saved))
	}
}

func TestConfiguredIdentityErrorsRedactPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SINGLE_LINE_SECRET")
	t.Setenv("DAGGER_IDENTITY", path)
	for _, create := range []bool{false, true} {
		if create {
			require.NoError(t, os.WriteFile(path, []byte("invalid"), 0600))
		}
		_, err := Load()
		require.ErrorContains(t, err, "DAGGER_IDENTITY")
		require.NotContains(t, err.Error(), "SINGLE_LINE_SECRET")
	}
}

func TestDefaultIdentityRequiresPrivateStorage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "identity")
	real := filepath.Join(t.TempDir(), "identity")
	original, err := loadOrCreate(real)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(real, path))
	_, err = loadOrCreate(path)
	require.ErrorContains(t, err, "regular identity file")
	t.Setenv("DAGGER_IDENTITY", path)
	mounted, err := Load()
	require.NoError(t, err)
	require.True(t, original.Equal(mounted))
	link := filepath.Join(t.TempDir(), "dagger")
	require.NoError(t, os.Symlink(filepath.Dir(real), link))
	_, err = loadOrCreate(filepath.Join(link, "identity"))
	require.ErrorContains(t, err, "identity directory")
	insecure := t.TempDir()
	require.NoError(t, os.Chmod(insecure, 0777))
	_, err = loadOrCreate(filepath.Join(insecure, "identity"))
	require.ErrorContains(t, err, "identity directory")
	require.NoFileExists(t, filepath.Join(insecure, "identity"))
	require.NoError(t, os.Chmod(filepath.Dir(real), 0770))
	_, err = loadOrCreate(real)
	require.ErrorContains(t, err, "identity directory")
}

func TestValidFingerprint(t *testing.T) {
	const id = "sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if !ValidFingerprint(id) {
		t.Fatal("valid fingerprint rejected")
	}
	for _, invalid := range []string{"", "bob", id + "=", id[:len(id)-1] + "B", id[:len(id)-1], id[7:]} {
		if ValidFingerprint(invalid) {
			t.Errorf("accepted %q", invalid)
		}
	}
}
