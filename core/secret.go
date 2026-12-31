package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
	"golang.org/x/crypto/argon2"
)

// Secret is a content-addressed secret.
type Secret struct {
	Handle         dagql.SessionResourceHandle
	URIVal         string
	NameVal        string
	PlaintextVal   []byte `json:"-"`
	SourceClientID string
	// PlaintextHeld marks a URI secret whose plaintext was read once, when it
	// was minted, and is held in PlaintextVal: reads use that value and never
	// ask a source client again. A host secret an owner approved for an agent
	// is minted so (see Server.AuthorizeSecret), so one approval reads the
	// owner's host once, rather than on every later use.
	PlaintextHeld bool
}

func (*Secret) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Secret",
		NonNull:   true,
	}
}

func (*Secret) TypeDescription() string {
	return "A reference to a secret value, which can be handled more safely than the value itself."
}

func (secret *Secret) Clone() *Secret {
	if secret == nil {
		return nil
	}
	cp := *secret
	if secret.PlaintextVal != nil {
		cp.PlaintextVal = append([]byte(nil), secret.PlaintextVal...)
	}
	return &cp
}

type persistedSecretPayload struct {
	Handle dagql.SessionResourceHandle `json:"handle,omitempty"`
	Name   string                      `json:"name,omitempty"`
}

func (secret *Secret) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	payload := persistedSecretPayload{}
	if secret != nil {
		payload.Handle = secret.Handle
		payload.Name = secret.NameVal
	}
	return encodePersistedObjectPayload(payload)
}

func (*Secret) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedSecretPayload
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted secret payload: %w", err)
		}
	}
	return &Secret{
		Handle:  persisted.Handle,
		NameVal: persisted.Name,
	}, nil
}

//nolint:dupl // symmetric with resolveSessionSocket; sharing hides Secret vs Socket semantics
func resolveSessionSecret(ctx context.Context, secret *Secret) (*Secret, error) {
	if secret == nil {
		return nil, nil
	}
	if secret.Handle == "" {
		return secret, nil
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session secret %q: current client metadata: %w", secret.Handle, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("resolve session secret %q: empty session ID", secret.Handle)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session secret %q: current dagql cache: %w", secret.Handle, err)
	}
	resolvedAny, err := cache.ResolveSessionResource(ctx, clientMetadata.SessionID, clientMetadata.ClientID, secret.Handle)
	if err != nil {
		return nil, err
	}
	resolved, ok := resolvedAny.(*Secret)
	if !ok {
		return nil, fmt.Errorf("resolve session secret %q: bound value is %T", secret.Handle, resolvedAny)
	}
	if resolved.Handle != "" {
		return nil, fmt.Errorf("resolve session secret %q: bound secret is still a handle", secret.Handle)
	}
	return resolved, nil
}

func (secret *Secret) Name(ctx context.Context) (string, error) {
	resolved, err := resolveSessionSecret(ctx, secret)
	if err != nil {
		return "", err
	}
	if resolved == nil {
		return "", nil
	}
	return resolved.NameVal, nil
}

func (secret *Secret) URI(ctx context.Context) (string, error) {
	resolved, err := resolveSessionSecret(ctx, secret)
	if err != nil {
		return "", err
	}
	if resolved == nil {
		return "", nil
	}
	return resolved.URIVal, nil
}

// Plaintext resolves the secret's value. Every value resolved is remembered
// for the current session (see SessionSecrets), so it can be scrubbed from
// what the session records outside an exec, such as LLM tool results.
func (secret *Secret) Plaintext(ctx context.Context) ([]byte, error) {
	plaintext, err := secret.resolvePlaintext(ctx)
	if err != nil {
		return nil, err
	}
	RecordSessionSecret(ctx, plaintext)
	return plaintext, nil
}

func (secret *Secret) resolvePlaintext(ctx context.Context) ([]byte, error) {
	if secret == nil {
		return nil, nil
	}
	if secret.Handle == "" {
		return secret.plaintext(ctx)
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session secret %q: current client metadata: %w", secret.Handle, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("resolve session secret %q: empty session ID", secret.Handle)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session secret %q: current dagql cache: %w", secret.Handle, err)
	}
	// Session-wide in-flight dedupe can make this call run under a client whose
	// attachables disconnect before other waiters finish. Try each same-session
	// binding so another live client can still provide the secret.
	candidates, err := cache.ResolveSessionResourceCandidates(ctx, clientMetadata.SessionID, clientMetadata.ClientID, secret.Handle)
	if err != nil {
		return nil, err
	}

	var errs error
	for _, candidate := range candidates {
		resolved, ok := candidate.Value.(*Secret)
		if !ok {
			return nil, fmt.Errorf("resolve session secret %q: bound value for client %q is %T", secret.Handle, candidate.ClientID, candidate.Value)
		}
		plaintext, retry, err := resolved.plaintextFromSessionResourceCandidate(ctx)
		if err == nil {
			return plaintext, nil
		}
		if !retry {
			return nil, err
		}
		errs = errors.Join(errs, fmt.Errorf("client %q: %w", candidate.ClientID, err))
	}

	if errs != nil {
		return nil, fmt.Errorf("resolve session secret %q: no available client binding: %w", secret.Handle, errs)
	}
	return nil, fmt.Errorf("resolve session secret %q: no available client binding", secret.Handle)
}

func (secret *Secret) plaintext(ctx context.Context) ([]byte, error) {
	if secret == nil {
		return nil, nil
	}
	if secret.URIVal == "" || secret.PlaintextHeld {
		return append([]byte(nil), secret.PlaintextVal...), nil
	}
	if secret.SourceClientID == "" {
		return nil, fmt.Errorf("secret %q: missing source client ID", secret.URIVal)
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	conn, _, err := query.SpecificClientAttachableConn(ctx, secret.SourceClientID, SpecificClientAttachableConnOpts{})
	if err != nil {
		return nil, err
	}
	resp, err := secrets.NewSecretsClient(conn).GetSecret(ctx, &secrets.GetSecretRequest{
		ID: secret.URIVal,
	})
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

func (secret *Secret) plaintextFromSessionResourceCandidate(ctx context.Context) ([]byte, bool, error) {
	if secret == nil {
		return nil, false, nil
	}
	if secret.URIVal == "" || secret.PlaintextHeld {
		return append([]byte(nil), secret.PlaintextVal...), false, nil
	}
	if secret.SourceClientID == "" {
		return nil, false, fmt.Errorf("secret %q: missing source client ID", secret.URIVal)
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, false, err
	}
	conn, ok, err := query.SpecificClientAttachableConn(ctx, secret.SourceClientID, SpecificClientAttachableConnOpts{
		IfAvailable: true,
	})
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, true, fmt.Errorf("no active session attachables for client %q", secret.SourceClientID)
	}
	resp, err := secrets.NewSecretsClient(conn).GetSecret(ctx, &secrets.GetSecretRequest{
		ID: secret.URIVal,
	})
	if err != nil {
		_, active, lookupErr := query.SpecificClientAttachableConn(ctx, secret.SourceClientID, SpecificClientAttachableConnOpts{
			IfAvailable: true,
		})
		if lookupErr != nil {
			return nil, false, lookupErr
		}
		if !active || isRetryableSessionAttachableErr(ctx, err) {
			return nil, true, err
		}
		return nil, false, err
	}
	return resp.Data, false, nil
}

func SecretHandleFromCacheKey(cacheKey string) dagql.SessionResourceHandle {
	if cacheKey == "" {
		return ""
	}
	return dagql.SessionResourceHandle(hashutil.HashStrings(cacheKey))
}

func SetSecretHandle(name string, accessor string) dagql.SessionResourceHandle {
	if accessor == "" {
		return ""
	}
	return dagql.SessionResourceHandle(hashutil.HashStrings(name, accessor))
}

func SecretHandleFromPlaintext(secretSalt []byte, plaintext []byte) dagql.SessionResourceHandle {
	const (
		timeCost = 10
		memory   = 2 * 1024
		threads  = 1
		keySize  = 32
	)
	key := argon2.IDKey(
		plaintext,
		secretSalt,
		timeCost,
		memory,
		threads,
		keySize,
	)
	b64Key := base64.RawStdEncoding.EncodeToString(key)
	return dagql.SessionResourceHandle(digest.Digest("argon2:" + b64Key))
}
