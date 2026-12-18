package shareauth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

const owner = "sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func TestPolicy(t *testing.T) {
	ctx := t.Context()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	foreign, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	const gitlab = "https://gitlab.example.net"
	for _, issuer := range []string{githubIssuer, gitlab, CloudIssuer} {
		keys := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test", Use: "sig", Algorithm: "RS256"}}}
		keySets.Store(issuer, &keyCache{next: time.Now().Add(time.Hour), keys: keys})
		t.Cleanup(func() { keySets.Delete(issuer) })
	}
	policy := func(rules ...Rule) *Policy {
		p, err := New(owner, "preview", rules, []string{"gitlab.example.net"})
		require.NoError(t, err)
		return p
	}
	sign := func(k *rsa.PrivateKey, claims map[string]any) string {
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: k}, (&jose.SignerOptions{}).WithHeader("kid", "test"))
		require.NoError(t, err)
		raw, err := jwt.Signed(signer).Claims(claims).Serialize()
		require.NoError(t, err)
		return raw
	}
	base := map[string]any{"aud": Audience(owner, "preview"), "exp": time.Now().Unix() + 600, "sub": "job"}
	for _, tc := range []struct {
		rule    Rule
		valid   map[string]any
		invalid map[string]any
	}{
		{
			rule:    Rule{"github", "github.com/acme/app@main"},
			valid:   map[string]any{"iss": githubIssuer, "repository": "acme/app", "ref_type": "branch", "ref": "refs/heads/main", "event_name": "push"},
			invalid: map[string]any{"event_name": "pull_request_target", "ref_type": "tag", "ref": "refs/heads/main2", "repository": "acme/other"},
		},
		{
			rule:    Rule{"gitlab", "gitlab.example.net/acme/team/app@main"},
			valid:   map[string]any{"iss": gitlab, "project_path": "acme/team/app", "ref_type": "branch", "ref": "main", "pipeline_source": "push"},
			invalid: map[string]any{"pipeline_source": "merge_request_event", "ref": "other", "ref_type": "tag", "job_project_path": "other", "project_path": "someone/app"},
		},
		{
			rule:    Rule{"user", "alice"},
			valid:   map[string]any{"iss": CloudIssuer, "sub": "share:user:alice", "dagger.cloud/peer": owner},
			invalid: map[string]any{"sub": "share:user:eve", "dagger.cloud/peer": "elsewhere"},
		},
		{
			rule:    Rule{"org", "acme"},
			valid:   map[string]any{"iss": CloudIssuer, "sub": "share:user:alice", "dagger.cloud/peer": owner, "dagger.cloud/member_of": []string{"acme"}},
			invalid: map[string]any{"sub": "share:token:ci", "dagger.cloud/member_of": []string{"other"}},
		},
		{
			rule:    Rule{"token", "ci"},
			valid:   map[string]any{"iss": CloudIssuer, "sub": "share:token:ci", "dagger.cloud/peer": owner},
			invalid: map[string]any{"sub": "share:user:ci", "dagger.cloud/peer": "elsewhere"},
		},
	} {
		t.Run(tc.rule.Kind, func(t *testing.T) {
			p := policy(tc.rule, Rule{"peer", "sha256:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA"})
			c := maps.Clone(base)
			maps.Copy(c, tc.valid)
			raw := sign(key, c)
			require.True(t, p.Allows(ctx, owner, []string{"bad", raw}))
			require.Equal(t, []string{raw}, ForAudience([]string{"bad", raw}, p.audience))
			require.Empty(t, ForAudience([]string{raw}, Audience(owner, "other")))
			require.False(t, p.Allows(ctx, "", []string{raw}))
			require.False(t, p.Allows(ctx, owner, []string{sign(foreign, c)}))
			maps.Copy(tc.invalid, map[string]any{"iss": "https://untrusted.invalid", "exp": time.Now().Unix() - 1, "nbf": time.Now().Unix() + 1000, "aud": Audience(owner, "other")})
			for k, v := range tc.invalid {
				bad := maps.Clone(c)
				bad[k] = v
				require.False(t, p.Allows(ctx, owner, []string{sign(key, bad)}), k)
			}
			delete(c, "exp")
			require.False(t, p.Allows(ctx, owner, []string{sign(key, c)}))
		})
	}
	require.True(t, policy(Rule{"peer", owner}).Allows(ctx, owner, nil))
	for _, rule := range []Rule{{"unknown", "alice"}, {"peer", "alice"}, {"github", "githab.com/acme/app@main"}, {"github", "github.com/acme/app"}, {"gitlab", "gitlab.example.net/acme/app@main"}, {"gitlab", "gitlab.com/a/b@*"}} {
		_, err := New(owner, "preview", []Rule{rule}, nil)
		require.Error(t, err)
	}
}

func TestFetchKeys(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/discovery/keys" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test"}}})
	}))
	defer srv.Close()
	previous := keyClient
	keyClient = srv.Client()
	defer func() { keyClient = previous }()
	ks, err := fetchKeys(t.Context(), srv.URL)
	require.NoError(t, err)
	require.Len(t, ks.Key("test"), 1)
}

func TestCloudNames(t *testing.T) {
	require.True(t, ValidCloudName("user", "a+b@example.test"))
	require.True(t, ValidCloudName("token", "acme/ci-token"))
	require.False(t, ValidCloudName("token", "acme/dag_acme_raw-secret"))
	require.False(t, ValidCloudName("user", "Alice"))
	require.False(t, ValidCloudName("org", strings.Repeat("a", 40)))
}
