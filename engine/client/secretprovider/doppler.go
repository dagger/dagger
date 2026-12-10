package secretprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type dopplerSecretWithTTL struct {
	expiresAt time.Time
	data      []byte
}

var (
	dopplerMutex       sync.RWMutex
	dopplerSecretCache = make(map[string]dopplerSecretWithTTL)
)

// dopplerProvider resolves doppler://PROJECT/CONFIG/SECRET using the Doppler
// CLI and its existing authentication (doppler login or DOPPLER_TOKEN).
func dopplerProvider(ctx context.Context, pathWithQuery string) ([]byte, error) {
	parsed, err := url.Parse(pathWithQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to parse secret URL %q: %w", pathWithQuery, err)
	}

	// This is the path part without query parameters such as ttl.
	key := parsed.Path

	var ttl time.Duration
	ttlStr := strings.TrimSpace(parsed.Query().Get("ttl"))
	if ttlStr != "" {
		ttl, err = time.ParseDuration(ttlStr)
		if err != nil {
			return nil, fmt.Errorf("invalid ttl %q provided for secret %q: %w", ttlStr, key, err)
		}
	}

	// Try to get from cache with read lock first.
	dopplerMutex.RLock()
	if existing, ok := dopplerSecretCache[key]; ok && !dopplerHasExpired(existing) {
		dopplerMutex.RUnlock()
		return append([]byte(nil), existing.data...), nil
	}
	dopplerMutex.RUnlock()

	// Need to fetch - acquire write lock.
	dopplerMutex.Lock()
	defer dopplerMutex.Unlock()

	// Double-check after acquiring write lock.
	if existing, ok := dopplerSecretCache[key]; ok && !dopplerHasExpired(existing) {
		return append([]byte(nil), existing.data...), nil
	}

	plaintext, err := resolveDoppler(ctx, key)
	if err != nil {
		return nil, err
	}

	data := dopplerSecretWithTTL{
		data: append([]byte(nil), plaintext...),
	}
	if ttl > 0 {
		data.expiresAt = time.Now().Add(ttl)
	}

	// Cache response.
	dopplerSecretCache[key] = data
	return append([]byte(nil), data.data...), nil
}

func dopplerHasExpired(data dopplerSecretWithTTL) bool {
	if data.expiresAt.IsZero() {
		return false
	}

	if data.expiresAt.After(time.Now()) {
		return false
	}

	return true
}

func resolveDoppler(ctx context.Context, key string) ([]byte, error) {
	parts := strings.Split(key, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, fmt.Errorf("invalid Doppler secret reference %q: expected PROJECT/CONFIG/SECRET", key)
	}

	cmd := exec.CommandContext(ctx, "doppler", "secrets", "get",
		"--project="+parts[0], "--config="+parts[1],
		"--plain", "--silent", "--no-check-version", "--", parts[2],
	)
	cmd.Env = os.Environ()
	termSet := false
	for i, env := range cmd.Env {
		if strings.HasPrefix(env, "TERM=") {
			cmd.Env[i] = "TERM=dumb"
			termSet = true
			break
		}
	}
	if !termSet {
		cmd.Env = append(cmd.Env, "TERM=dumb")
	}

	plaintext, err := cmd.Output()
	if err != nil {
		// The CLI exits non-zero for missing secrets and auth failures; its
		// stderr carries the reason, never the secret value.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(exitErr.Stderr))
		}
		return nil, fmt.Errorf("unable to lookup Doppler secret %q: %w", key, err)
	}
	// --plain prints the value with fmt.Println: strip exactly that newline so
	// multiline values (e.g. PEM keys) are returned byte-for-byte.
	return bytes.TrimSuffix(plaintext, []byte("\n")), nil
}
