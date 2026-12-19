package shareauth

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const githubIssuer = "https://token.actions.githubusercontent.com"

type claims struct {
	jwt.Claims
	Ref        string   `json:"ref"`
	RefType    string   `json:"ref_type"`
	Repository string   `json:"repository"`
	Event      string   `json:"event_name"`
	Project    string   `json:"project_path"`
	JobProject string   `json:"job_project_path"`
	Source     string   `json:"pipeline_source"`
	Peer       string   `json:"dagger.cloud/peer"`
	Orgs       []string `json:"dagger.cloud/member_of"`
}

// ForAudience is a client-side disclosure filter. The engine verifies the
// signature and the audience independently before granting access.
func ForAudience(tokens []string, audience string) []string {
	var matched []string
	for _, raw := range tokens {
		if _, issuer := parse(raw, audience); issuer != "" {
			matched = append(matched, raw)
		}
	}
	return matched
}

func parse(raw, audience string) (*jwt.JSONWebToken, string) {
	if audience == "" || len(raw) > 32768 || strings.Count(raw, ".") != 2 {
		return nil, ""
	}
	signed, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(signed.Headers) != 1 || signed.Headers[0].KeyID == "" {
		return nil, ""
	}
	var hint jwt.Claims
	if signed.UnsafeClaimsWithoutVerification(&hint) != nil || !hint.Audience.Contains(audience) {
		return nil, ""
	}
	return signed, hint.Issuer
}

func (p *Policy) verify(ctx context.Context, peer, raw string) bool {
	// Use unverified claims only to select a previously configured issuer.
	signed, issuer := parse(raw, p.audience)
	if issuer == "" {
		return false
	}
	if issuer == CloudIssuer {
		if len(p.cloud) == 0 {
			return false
		}
	} else if !slices.ContainsFunc(p.jobs, func(j job) bool { return j.issuer == issuer }) {
		return false
	}
	keys, err := issuerKeys(ctx, issuer)
	if err != nil {
		return false
	}
	for _, key := range keys.Key(signed.Headers[0].KeyID) {
		pub, ok := key.Key.(*rsa.PublicKey)
		if !ok || (key.Use != "" && key.Use != "sig") || (key.Algorithm != "" && key.Algorithm != "RS256") {
			continue
		}
		var c claims
		if signed.Claims(pub, &c) != nil || c.Expiry == nil || c.Subject == "" {
			continue
		}
		expected := jwt.Expected{Issuer: issuer, AnyAudience: jwt.Audience{p.audience}, Time: time.Now()}
		if c.ValidateWithLeeway(expected, 0) != nil || !expected.Time.Before(c.Expiry.Time()) {
			continue
		}
		return p.match(peer, c)
	}
	return false
}

func (p *Policy) match(peer string, c claims) bool {
	if c.Issuer == CloudIssuer {
		if c.Peer != peer {
			return false
		}
		for _, rule := range p.cloud {
			switch rule.Kind {
			case "user", "token":
				if c.Subject == "share:"+rule.Kind+":"+rule.ID {
					return true
				}
			case "org":
				if strings.HasPrefix(c.Subject, "share:user:") && slices.Contains(c.Orgs, rule.ID) {
					return true
				}
			}
		}
		return false
	}
	if c.RefType != "branch" {
		return false
	}
	for _, j := range p.jobs {
		if c.Issuer == j.issuer && j.matches(j, c) {
			return true
		}
	}
	return false
}

// Cache only public keys. Limit refreshes per issuer, including on failure.
type keyCache struct {
	sync.Mutex
	next time.Time
	keys jose.JSONWebKeySet
	err  error
}

var keySets sync.Map
var keyClient = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func issuerKeys(ctx context.Context, issuer string) (jose.JSONWebKeySet, error) {
	value, _ := keySets.LoadOrStore(issuer, &keyCache{})
	cache := value.(*keyCache)
	cache.Lock()
	defer cache.Unlock()
	if time.Now().After(cache.next) {
		cache.keys, cache.err = fetchKeys(ctx, issuer)
		ttl := 3 * time.Minute
		if cache.err != nil {
			ttl = 5 * time.Second
		}
		cache.next = time.Now().Add(ttl)
	}
	return cache.keys, cache.err
}

func fetchKeys(ctx context.Context, issuer string) (jose.JSONWebKeySet, error) {
	var keys jose.JSONWebKeySet
	path := "/oauth/discovery/keys"
	switch issuer {
	case CloudIssuer:
		path = "/jwks"
	case githubIssuer:
		path = "/.well-known/jwks"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+path, nil)
	if err != nil {
		return keys, err
	}
	res, err := keyClient.Do(req)
	if err != nil {
		return keys, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return keys, errors.New("cannot load issuer keys")
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&keys)
	return keys, err
}
