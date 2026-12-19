package clientidentity

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// A session offers proof support before disclosing any public key. The engine
// derives the fingerprint itself, only after it verifies the signature.
const (
	OfferHeader     = "X-Dagger-Identity-Proof"
	ChallengeHeader = "X-Dagger-Identity-Challenge"
	Protocol        = "ml-dsa-44-v1"
	proofContext    = "dagger/session-attachables/client/v1"
)

// Signer is short lived. Never place a signing key in client metadata.
type Signer struct {
	key      *mldsa.PrivateKey
	required bool
}

// ForSession never generates a key. An explicitly provisioned identity
// requires engine support. Existing default keys can still use older engines.
func ForSession() (Signer, error) {
	if path, ok := ConfiguredPath(); ok {
		key, err := loadConfigured(path)
		return Signer{key: key, required: true}, err
	}
	path := DefaultPath()
	if path == "" {
		return Signer{}, nil
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return Signer{}, nil
	}
	key, err := readDefault(path)
	return Signer{key: key}, err
}

func (s Signer) Enabled() bool { return s.key != nil }

// Fingerprint identifies the same key used for this session, even if the
// identity file is rotated while the session is running.
func (s Signer) Fingerprint() (string, error) {
	if !s.Enabled() {
		return "", nil
	}
	return Fingerprint(s.key.PublicKey())
}

func NewChallenge() string {
	var nonce [32]byte
	rand.Read(nonce[:])
	return base64.RawURLEncoding.EncodeToString(nonce[:])
}

// The exact metadata header commits to the session ID, client ID and session
// token. The engine creates a fresh challenge for this connection only.
func transcript(challenge, metadata string) ([]byte, error) {
	nonce, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	if err != nil || len(nonce) != 32 || metadata == "" {
		return nil, errors.New("invalid client identity challenge")
	}
	digest := sha256.Sum256([]byte(metadata))
	return append(nonce, digest[:]...), nil
}

// Respond completes the negotiated upgrade before either end starts gRPC.
// Legacy peers exchange only the original zero byte.
func (s Signer) Respond(conn io.ReadWriter, challenge, metadata string) error {
	if challenge == "" {
		if s.required {
			return errors.New("DAGGER_IDENTITY requires an engine that verifies client identities")
		}
		_, err := conn.Write([]byte{0})
		return err
	}
	if s.key == nil {
		return errors.New("unsolicited client identity challenge")
	}
	msg, err := transcript(challenge, metadata)
	if err != nil {
		return err
	}
	signature, err := s.key.Sign(nil, msg, &mldsa.Options{Context: proofContext})
	if err != nil {
		return fmt.Errorf("sign client identity: %w", err)
	}
	proof := append([]byte{1}, s.key.PublicKey().Bytes()...)
	if _, err := conn.Write(append(proof, signature...)); err != nil {
		return err
	}
	var accepted [1]byte
	if _, err := io.ReadFull(conn, accepted[:]); err != nil || accepted[0] != 1 {
		return errors.New("engine did not accept client identity")
	}
	return nil
}

// Verify reads one fixed-size proof. The key and signature lengths come
// from the negotiated protocol, never from the peer.
func Verify(conn io.ReadWriter, challenge, metadata string) (string, error) {
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		return "", err
	}
	if challenge == "" && ack[0] == 0 {
		return "", nil
	}
	if challenge == "" || ack[0] != 1 {
		return "", errors.New("unexpected client identity acknowledgement")
	}
	msg, err := transcript(challenge, metadata)
	if err != nil {
		return "", err
	}
	params := mldsa.MLDSA44()
	n := params.PublicKeySize()
	proof := make([]byte, n+params.SignatureSize())
	if _, err := io.ReadFull(conn, proof); err != nil {
		return "", err
	}
	pub, err := mldsa.NewPublicKey(params, proof[:n])
	if err != nil {
		return "", err
	}
	if err := mldsa.Verify(pub, msg, proof[n:], &mldsa.Options{Context: proofContext}); err != nil {
		return "", errors.New("invalid client identity proof")
	}
	fp, err := Fingerprint(pub)
	if err != nil {
		return "", err
	}
	if _, err := conn.Write([]byte{1}); err != nil {
		return "", err
	}
	return fp, nil
}
