package secretprovider

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Stub the doppler CLI: echo the args to a file, then mimic `--plain` output
// (value + one newline) or the CLI's missing-secret failure.
const dopplerStub = `#!/bin/sh
printf '%s\n' "$@" > "$DOPPLER_STUB_ARGS"
if [ -n "$DOPPLER_STUB_TERM" ]; then
  printf '%s' "$TERM" > "$DOPPLER_STUB_TERM"
fi
if [ -n "$DOPPLER_STUB_COUNT" ]; then
  count=0
  if [ -f "$DOPPLER_STUB_COUNT" ]; then
    count=$(cat "$DOPPLER_STUB_COUNT")
  fi
  count=$((count + 1))
  printf '%s' "$count" > "$DOPPLER_STUB_COUNT"
fi
for last; do :; done
case "$last" in
  MISSING) echo "Doppler Error: Could not find requested secret: MISSING" >&2; exit 1 ;;
  EMPTY) printf '\n' ;;
  PEM) printf -- '-----BEGIN KEY-----\nabc\n-----END KEY-----\n\n' ;;
  *) printf ' tok en \n' ;;
esac
`

func resetDopplerCache() {
	dopplerMutex.Lock()
	defer dopplerMutex.Unlock()
	dopplerSecretCache = make(map[string]dopplerSecretWithTTL)
}

func TestDopplerProvider(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	resetDopplerCache()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "doppler"), []byte(dopplerStub), 0o755))
	argsFile := filepath.Join(dir, "args")
	termFile := filepath.Join(dir, "term")
	countFile := filepath.Join(dir, "count")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOPPLER_STUB_ARGS", argsFile)
	t.Setenv("DOPPLER_STUB_TERM", termFile)
	t.Setenv("DOPPLER_STUB_COUNT", countFile)
	t.Setenv("TERM", "xterm-256color")

	secret, err := dopplerProvider(t.Context(), "backend/prd/API_KEY")
	require.NoError(t, err)
	require.Equal(t, " tok en ", string(secret))
	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	require.Equal(t, "secrets\nget\n--project=backend\n--config=prd\n--plain\n--silent\n--no-check-version\n--\nAPI_KEY\n", string(args))
	term, err := os.ReadFile(termFile)
	require.NoError(t, err)
	require.Equal(t, "dumb", string(term))

	secret, err = dopplerProvider(t.Context(), "backend/prd/EMPTY")
	require.NoError(t, err)
	require.Empty(t, secret)

	secret, err = dopplerProvider(t.Context(), "backend/prd/PEM")
	require.NoError(t, err)
	require.Equal(t, "-----BEGIN KEY-----\nabc\n-----END KEY-----\n", string(secret))

	_, err = dopplerProvider(t.Context(), "backend/prd/MISSING")
	require.ErrorContains(t, err, "Could not find requested secret")

	resetDopplerCache()
	require.NoError(t, os.Remove(countFile))

	secret, err = dopplerProvider(t.Context(), "backend/prd/CACHED?ttl=1h")
	require.NoError(t, err)
	require.Equal(t, " tok en ", string(secret))
	secret, err = dopplerProvider(t.Context(), "backend/prd/CACHED?ttl=1h")
	require.NoError(t, err)
	require.Equal(t, " tok en ", string(secret))
	count, err := os.ReadFile(countFile)
	require.NoError(t, err)
	require.Equal(t, "1", string(count))

	resetDopplerCache()
	require.NoError(t, os.Remove(countFile))
	_, err = dopplerProvider(t.Context(), "backend/prd/CACHED?ttl=1ms")
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond)
	_, err = dopplerProvider(t.Context(), "backend/prd/CACHED?ttl=1ms")
	require.NoError(t, err)
	count, err = os.ReadFile(countFile)
	require.NoError(t, err)
	require.Equal(t, "2", string(count))

	_, err = dopplerProvider(t.Context(), "backend/prd/API_KEY?ttl=nope")
	require.ErrorContains(t, err, "invalid ttl")

	require.NoError(t, os.Remove(argsFile))
	for _, key := range []string{"", "API_KEY", "backend/API_KEY", "backend//API_KEY", "/prd/API_KEY", "backend/prd/", "backend/prd/a/API_KEY"} {
		_, err := dopplerProvider(t.Context(), key)
		require.ErrorContains(t, err, "expected PROJECT/CONFIG/SECRET", key)
	}
	require.NoFileExists(t, argsFile, "invalid references must not invoke the CLI")
}
