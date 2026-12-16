// Package hostkey is the identity of a host: a keypair in the user's state
// directory. The host ID is a hash of the public key. A client proves its host
// ID with a signature of a challenge from the engine.
//
// A key is a hybrid of Ed25519 and ML-DSA-65 (FIPS 204, post-quantum). A
// signature is valid only when both signatures are valid.
package hostkey

import (
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"google.golang.org/grpc"
)

const (
	// FileName is the name of the key file in the state directory.
	FileName = "host_key"
	pemType  = "DAGGER HOST KEY"

	// idLen is the length of a host ID: 128 bits in base32.
	idLen = 26

	// proofContext separates the signatures of a proof from other signatures.
	proofContext = "dagger host proof v1"
	idPrefix     = "dagger host id v1\x00"
)

var (
	mldsaParams = mldsa.MLDSA65()
	idEncoding  = base32.StdEncoding.WithPadding(base32.NoPadding)
)

// Key is the private key of a host.
type Key struct {
	ed    ed25519.PrivateKey
	mldsa *mldsa.PrivateKey
	id    string
}

// ID returns the host ID: the first 128 bits of a SHA-256 hash of the public
// key, in base32. For example: "QZ5KJ3M7RW2XPLA4DT6YH8NVBE".
func (k *Key) ID() string { return k.id }

// PublicKey returns the public key: the Ed25519 key, then the ML-DSA key.
func (k *Key) PublicKey() []byte {
	return append(append([]byte{}, k.ed.Public().(ed25519.PublicKey)...), k.mldsa.PublicKey().Bytes()...)
}

// Sign signs a challenge of the engine. The signature is the Ed25519
// signature, then the ML-DSA signature.
func (k *Key) Sign(challenge []byte) ([]byte, error) {
	edSig, err := k.ed.Sign(nil, challenge, &ed25519.Options{Context: proofContext})
	if err != nil {
		return nil, err
	}
	mlSig, err := k.mldsa.Sign(rand.Reader, challenge, &mldsa.Options{Context: proofContext})
	if err != nil {
		return nil, err
	}
	return append(edSig, mlSig...), nil
}

// Verify checks a signature of a challenge, and returns the host ID of the
// public key.
func Verify(publicKey, challenge, signature []byte) (string, error) {
	if len(publicKey) != ed25519.PublicKeySize+mldsaParams.PublicKeySize() ||
		len(signature) != ed25519.SignatureSize+mldsaParams.SignatureSize() {
		return "", errors.New("host key: the public key or the signature has the wrong size")
	}
	edPub, mlPub := publicKey[:ed25519.PublicKeySize], publicKey[ed25519.PublicKeySize:]
	edSig, mlSig := signature[:ed25519.SignatureSize], signature[ed25519.SignatureSize:]
	if err := ed25519.VerifyWithOptions(edPub, challenge, edSig, &ed25519.Options{Context: proofContext}); err != nil {
		return "", fmt.Errorf("host key: Ed25519: %w", err)
	}
	pk, err := mldsa.NewPublicKey(mldsaParams, mlPub)
	if err != nil {
		return "", fmt.Errorf("host key: ML-DSA: %w", err)
	}
	if err := mldsa.Verify(pk, challenge, mlSig, &mldsa.Options{Context: proofContext}); err != nil {
		return "", fmt.Errorf("host key: ML-DSA: %w", err)
	}
	return idOf(publicKey), nil
}

// IsID reports whether s has the form of a host ID: 26 upper-case letters
// and digits 2 to 7.
func IsID(s string) bool {
	if len(s) != idLen {
		return false
	}
	for _, r := range s {
		if (r < 'A' || r > 'Z') && (r < '2' || r > '7') {
			return false
		}
	}
	return true
}

func idOf(publicKey []byte) string {
	sum := sha256.Sum256(append([]byte(idPrefix), publicKey...))
	return idEncoding.EncodeToString(sum[:16])
}

// Load reads the key in dir. If there is no key, it makes one. Concurrent
// clients get the same key.
func Load(dir string) (*Key, error) {
	path := filepath.Join(dir, FileName)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return parse(data)
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read host key: %w", err)
		}
		if err := create(dir, path); err != nil && !os.IsExist(err) {
			return nil, fmt.Errorf("create host key: %w", err)
		}
	}
}

// create writes a new key to path. It fails with an error that os.IsExist
// reports if another client made a key first.
func create(dir, path string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	seed := make([]byte, ed25519.SeedSize+mldsa.PrivateKeySize)
	if _, err := rand.Read(seed); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, FileName)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if err := pem.Encode(tmp, &pem.Block{Type: pemType, Bytes: seed}); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// A link, not a rename: it does not replace the key of another client.
	return os.Link(tmp.Name(), path)
}

func parse(data []byte) (*Key, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != pemType || len(block.Bytes) != ed25519.SeedSize+mldsa.PrivateKeySize {
		return nil, errors.New("host key: the file is not a host key")
	}
	ml, err := mldsa.NewPrivateKey(mldsaParams, block.Bytes[ed25519.SeedSize:])
	if err != nil {
		return nil, fmt.Errorf("host key: %w", err)
	}
	k := &Key{ed: ed25519.NewKeyFromSeed(block.Bytes[:ed25519.SeedSize]), mldsa: ml}
	k.id = idOf(k.PublicKey())
	return k, nil
}

// Attachable serves the HostKey service with a key.
type Attachable struct{ Key *Key }

func (a Attachable) Register(srv *grpc.Server) { RegisterHostKeyServer(srv, a) }

func (a Attachable) Prove(_ context.Context, req *ProveRequest) (*ProveResponse, error) {
	sig, err := a.Key.Sign(req.Challenge)
	if err != nil {
		return nil, err
	}
	return &ProveResponse{PublicKey: a.Key.PublicKey(), Signature: sig}, nil
}

// Prove asks a client to prove that it has the key of hostID.
func Prove(ctx context.Context, conn *grpc.ClientConn, hostID string) error {
	challenge := make([]byte, 32)
	if _, err := rand.Read(challenge); err != nil {
		return err
	}
	resp, err := NewHostKeyClient(conn).Prove(ctx, &ProveRequest{Challenge: challenge})
	if err != nil {
		return fmt.Errorf("prove host ID: %w", err)
	}
	id, err := Verify(resp.PublicKey, challenge, resp.Signature)
	if err != nil {
		return err
	}
	if id != hostID {
		return fmt.Errorf("the host key of the client is for host %s, not %s", id, hostID)
	}
	return nil
}
