package daggercmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/BurntSushi/toml"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/secretprovider"
	"github.com/dagger/dagger/engine/session/hostkey"
	"github.com/dagger/dagger/internal/userconfig"
)

// A share grants access. A route selects a provider. Neither implies the other.
type hostConfig struct {
	access engine.HostAccess
	target string
	parts  engine.HostResources
}

func loadHostConfig() (hostConfig, error) {
	path := userconfig.Path()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return hostConfig{}, nil
	}
	if err != nil {
		return hostConfig{}, fmt.Errorf("read host config: %w", err)
	}
	cfg, err := parseHostConfig(data)
	if err != nil {
		return hostConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parseHostConfig(data []byte) (hostConfig, error) {
	var cfg hostConfig
	var rules struct {
		Share []struct {
			With  string   `toml:"with"`
			Allow []string `toml:"allow"`
		} `toml:"share"`
		Route []struct {
			Match string `toml:"match"`
			To    string `toml:"to"`
		} `toml:"route"`
	}
	md, err := toml.Decode(string(data), &rules)
	if err != nil {
		// Unrelated settings are read leniently. Never ignore a broken rule.
		if bytes.Contains(data, []byte("share")) || bytes.Contains(data, []byte("route")) {
			return cfg, fmt.Errorf("parse host config: %w", err)
		}
		return cfg, nil
	}
	for _, key := range md.Undecoded() {
		if key[0] == "share" || key[0] == "route" {
			return cfg, fmt.Errorf("unknown host setting %q", key)
		}
	}
	valid := func(part string) bool {
		return slices.Contains(engine.HostParts, part) || slices.Contains(secretprovider.Schemes(), part)
	}
	if len(rules.Share) > 0 {
		cfg.access = make(engine.HostAccess)
	}
	for _, rule := range rules.Share {
		if !hostkey.IsID(rule.With) || len(rule.Allow) == 0 {
			return cfg, errors.New("[[share]] requires a host ID in with and a nonempty allow list")
		}
		for _, part := range rule.Allow {
			if !valid(part) {
				return cfg, fmt.Errorf("share.allow: unknown host resource %q", part)
			}
			cfg.access[rule.With] = append(cfg.access[rule.With], part)
		}
	}
	for _, rule := range rules.Route {
		if !hostkey.IsID(rule.To) {
			return cfg, errors.New("[[route]] requires a host ID in to")
		}
		if !valid(rule.Match) {
			return cfg, fmt.Errorf("route.match: unknown host resource %q", rule.Match)
		}
		if cfg.target != "" && cfg.target != rule.To {
			return cfg, errors.New("this version supports only one host route target per session")
		}
		cfg.target = rule.To
		cfg.parts = append(cfg.parts, rule.Match)
	}
	return cfg, nil
}

func (cfg hostConfig) offered() engine.HostResources {
	var parts engine.HostResources
	for _, grants := range cfg.access {
		parts = append(parts, grants...)
	}
	slices.Sort(parts)
	return slices.Compact(parts)
}
