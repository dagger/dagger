package gitutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The helper runs in a second process, as it does in the engine.
func TestCredentialProviderRedirect(t *testing.T) {
	if os.Getenv("DAGGER_TEST_CREDENTIAL_HELPER") == "1" {
		if err := GitCredential(os.Args[len(os.Args)-1], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "git HTTP credential lookup failed")
			fmt.Fprintln(os.Stdout, "quit=true")
		}
		os.Exit(0)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old.git/info/refs" {
			if r.Header.Get("Authorization") != "" {
				t.Error("unexpected credentials on redirect")
			}
			http.Redirect(w, r, "/new.git/info/refs?service=git-upload-pack", http.StatusMovedPermanently)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "user" || pass != "token" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "1111111111111111111111111111111111111111\trefs/heads/main\n")
	}))
	defer srv.Close()
	opt, cleanup, err := WithCredentialProvider(t.Context(), func(_ context.Context, remote string) (string, string, error) {
		if remote != srv.URL+"/new.git" {
			return "", "", errors.New("private provider failure")
		}
		return "user", "token", nil
	})
	require.NoError(t, err)
	defer cleanup()
	cli := NewEngineGitCLI(opt, WithEnv("DAGGER_TEST_CREDENTIAL_HELPER=1"), WithConfig(map[string]string{
		"credential.helper": `!"$DAGGER_GIT_HELPER" -test.run=^TestCredentialProviderRedirect$ --`,
	}))
	data, err := cli.Run(t.Context(), "ls-remote", srv.URL+"/old.git")
	require.NoError(t, err)
	require.Contains(t, string(data), "refs/heads/main")
	_, err = cli.Run(t.Context(), "ls-remote", srv.URL+"/other.git")
	require.ErrorContains(t, err, "credential lookup failed")
	require.NotContains(t, err.Error(), "private provider failure")
}
