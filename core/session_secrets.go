package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/dagger/dagger/engine/engineutil"
)

// SessionSecrets is the set of secret plaintexts a Dagger session has
// resolved, so text the session records from outside an exec (LLM tool
// results) can be scrubbed of them, the way an exec's output is scrubbed of
// the secrets mounted into it. It lives in memory for the session's lifetime
// and is never persisted.
type SessionSecrets struct {
	mu     sync.RWMutex
	values map[string]struct{}
}

func NewSessionSecrets() *SessionSecrets {
	return &SessionSecrets{values: map[string]struct{}{}}
}

// Record remembers a resolved plaintext. Empty and whitespace-only values are
// ignored: scrubbing them would mangle unrelated text.
//
// Its JSON-escaped forms are remembered too: a secret with a quote, a
// backslash or a newline (a PEM key) reaches a tool result escaped whenever
// the result is JSON, e.g. a list a module function returns.
func (s *SessionSecrets) Record(plaintext []byte) {
	if s == nil || len(bytes.TrimSpace(plaintext)) == 0 {
		return
	}
	value := string(plaintext)
	forms := append([]string{value}, jsonEscapedForms(value)...)
	if trimmed := strings.TrimSpace(value); trimmed != value {
		forms = append(forms, jsonEscapedForms(trimmed)...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, form := range forms {
		s.values[form] = struct{}{}
	}
}

// jsonEscapedForms returns how v appears inside a JSON string, with and
// without HTML escaping, when that differs from v.
func jsonEscapedForms(v string) []string {
	var forms []string
	for _, escapeHTML := range []bool{true, false} {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(escapeHTML)
		if err := enc.Encode(v); err != nil {
			continue
		}
		escaped := strings.TrimSuffix(buf.String(), "\n")
		escaped = strings.TrimSuffix(strings.TrimPrefix(escaped, `"`), `"`)
		if escaped != v && !slices.Contains(forms, escaped) {
			forms = append(forms, escaped)
		}
	}
	return forms
}

// Scrub replaces every recorded plaintext in text with "***". A nil set
// scrubs nothing.
func (s *SessionSecrets) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	values := make([]string, 0, len(s.values))
	for v := range s.values {
		values = append(values, v)
	}
	s.mu.RUnlock()
	return engineutil.ScrubSecretValues(values, text)
}

// ScrubSessionSecretsWriter wraps w so each write is scrubbed of the secrets
// the current session has resolved by the time it is written, for text a
// tool logs to its span itself. Each write is scrubbed on its own: a secret
// split across two writes passes. Without a session set, w is returned as
// is.
func ScrubSessionSecretsWriter(ctx context.Context, w io.Writer) io.Writer {
	secrets, err := currentSessionSecrets(ctx)
	if err != nil || secrets == nil {
		return w
	}
	return &sessionSecretsWriter{w: w, secrets: secrets}
}

type sessionSecretsWriter struct {
	w       io.Writer
	secrets *SessionSecrets
}

func (s *sessionSecretsWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(s.w, s.secrets.Scrub(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// RecordSessionSecret remembers a plaintext resolved for, or handed to the
// engine by (setSecret), the current session. Best effort: a context outside
// any session (e.g. a unit test, or engine-internal resolution with no
// client) has no set to record into.
func RecordSessionSecret(ctx context.Context, plaintext []byte) {
	if len(plaintext) == 0 {
		return
	}
	secrets, err := currentSessionSecrets(ctx)
	if err != nil {
		return
	}
	secrets.Record(plaintext)
}

// currentSessionSecrets returns the current session's resolved secrets, or
// nil when the session keeps none.
func currentSessionSecrets(ctx context.Context) (*SessionSecrets, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	return query.SessionSecrets(ctx)
}
