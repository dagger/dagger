package daggercmd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrg/xdg"
	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/dagger/dagger/internal/cloud/auth"
	"github.com/dagger/dagger/internal/shareauth"
)

func shareRules(ctx context.Context, values []string) ([]shareauth.Rule, error) {
	if len(values) == 0 {
		return nil, errors.New("use --allow to specify who can use the service")
	}
	var rules []shareauth.Rule
	for _, value := range values {
		kind, name, ok := strings.Cut(value, "://")
		if !ok || name == "" || len(value) > 1024 || strings.ContainsAny(value, " \t\n\r") {
			return nil, errors.New("expected --allow SCHEME://IDENTITY")
		}
		var err error
		id := name
		switch kind {
		case "peer":
			id, err = clientidentity.ParsePeerID(name)
		case "user", "org", "token":
			if !shareauth.ValidCloudName(kind, name) {
				return nil, errors.New("expected user://EMAIL, org://ORG or token://ORG/NAME")
			}
			id, err = pinShareIdentity(ctx, filepath.Join(xdg.StateHome, "dagger", "share-identities"), kind, name, auth.ResolveShareIdentity)
		case "github", "gitlab":
			err = shareauth.ValidateJob(kind, name)
		default:
			return nil, errors.New("expected peer://, user://, org://, token://, github:// or gitlab://")
		}
		if err != nil {
			return nil, err
		}
		rules = append(rules, shareauth.Rule{Kind: kind, ID: id})
	}
	return rules, nil
}

// Pin on first use. A rename must never transfer a grant to a new owner of
// the old name. Publish complete files without replacing concurrent pins.
func pinShareIdentity(ctx context.Context, dir, kind, name string, resolve func(context.Context, string, string) (string, error)) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", errors.New("cannot locate the user state directory")
	}
	path := filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(kind+"://"+name))))
	valid := func(id string) bool {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(id)
		return err == nil && len(raw) == 32 && len(id) == 43
	}
	data, err := os.ReadFile(path)
	if err == nil {
		if !valid(string(data)) {
			return "", errors.New("invalid pinned Cloud identity")
		}
		return string(data), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	id, err := resolve(ctx, kind, name)
	if err != nil {
		return "", fmt.Errorf("resolve %s identity: %w", kind, err)
	}
	if !valid(id) {
		return "", errors.New("invalid Cloud identity")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".pin-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(id)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			existing, readErr := os.ReadFile(path)
			if readErr == nil && string(existing) == id {
				return id, nil
			}
		}
		return "", fmt.Errorf("pin Cloud identity: %w", err)
	}
	return id, nil
}
