package daggercmd

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/internal/userconfig"
	toml "github.com/pelletier/go-toml"
	"github.com/spf13/pflag"
)

var providerFlags client.DefaultProviders
var useProviderSettings bool

func installProviderFlags(parent *pflag.FlagSet) {
	flags := pflag.NewFlagSet(string(maySelectProviders), pflag.ContinueOnError)
	flags.StringVar(&providerFlags.Secret, "secret-provider", "", "Resolve one secret scheme with a trusted provider (SCHEME=ADDRESS)")
	flags.StringVar(&providerFlags.Mac, "mac-provider", "", "Run Mac commands on a trusted provider at `socket` (FINGERPRINT::NAME, unix:///path or unencrypted tcp://host:port)")
	flags.StringVar(&providerFlags.GitAuth, "git-auth-provider", "", "Get Git HTTP credentials from a trusted `socket` (FINGERPRINT::NAME, unix:///path or unencrypted tcp://host:port)")
	flags.StringVar(&providerFlags.RegistryAuth, "registry-auth-provider", "", "Get registry credentials from a trusted `socket` (FINGERPRINT::NAME, unix:///path or unencrypted tcp://host:port)")
	setFlagSetCapabilities(flags, maySelectProviders)
	parent.AddFlagSet(flags)
}

func applyProviderDefaults(params *client.Params) error {
	// Joining a session uses the parent client's provider settings.
	if client.NestedSession() {
		if providerFlags != (client.DefaultProviders{}) {
			return errors.New("select providers on the client that starts the session")
		}
		return nil
	}
	cfg, err := readProviderDefaults(userconfig.Path())
	if err != nil {
		return err
	}
	p := &params.DefaultProviders
	p.Secret = cmp.Or(providerFlags.Secret, p.Secret, cfg.Secret)
	p.Mac = cmp.Or(providerFlags.Mac, p.Mac, cfg.Mac)
	p.GitAuth = cmp.Or(providerFlags.GitAuth, p.GitAuth, cfg.GitAuth)
	p.RegistryAuth = cmp.Or(providerFlags.RegistryAuth, p.RegistryAuth, cfg.RegistryAuth)
	return p.Validate()
}

// Only read the user file. A workspace cannot select a provider. Ignore
// unrelated settings, but never fall back after a misspelled provider key.
func readProviderDefaults(path string) (client.DefaultProviders, error) {
	var p client.DefaultProviders
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("read provider config: %w", err)
	}
	doc, err := toml.LoadBytes(data)
	if err != nil {
		if !bytes.Contains(data, []byte("providers")) {
			return p, nil
		}
		return p, fmt.Errorf("invalid provider config in %s", path)
	}
	if doc.Get("providers") == nil {
		return p, nil
	}
	table, ok := doc.Get("providers").(*toml.Tree)
	if !ok || toml.NewDecoder(strings.NewReader(table.String())).Strict(true).Decode(&p) != nil {
		return p, fmt.Errorf("invalid [providers] in %s: expected mac, git-auth, registry-auth or secret", path)
	}
	return p, nil
}
