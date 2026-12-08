package hostkey

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKey(t *testing.T) {
	dir := t.TempDir()
	k, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !IsID(k.ID()) {
		t.Fatalf("bad ID %q", k.ID())
	}
	again, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID() != k.ID() {
		t.Fatalf("ID changed: %s, %s", k.ID(), again.ID())
	}
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}

	challenge := []byte("challenge")
	sig, err := k.Sign(challenge)
	if err != nil {
		t.Fatal(err)
	}
	id, err := Verify(k.PublicKey(), challenge, sig)
	if err != nil || id != k.ID() {
		t.Fatalf("verify: %q, %v", id, err)
	}
	if _, err := Verify(k.PublicKey(), []byte("other"), sig); err == nil {
		t.Fatal("a signature of another challenge is valid")
	}
	other, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(other.PublicKey(), challenge, sig); err == nil {
		t.Fatal("a signature is valid with another key")
	}
}
