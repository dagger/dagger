package core

import (
	"bytes"
	"context"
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
func (s *SessionSecrets) Record(plaintext []byte) {
	if s == nil || len(bytes.TrimSpace(plaintext)) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[string(plaintext)] = struct{}{}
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
