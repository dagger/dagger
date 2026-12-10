package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/dagger/dagger/engine/slog"
)

// SDKScopeKey returns the original key for a resolved workspace path. Only a
// new scope receives a new key. Callers must reconcile the config first.
func SDKScopeKey(entry SDKEntry, configDir, workspacePath string) (string, bool, error) {
	var match string
	found := false
	for _, key := range slices.Sorted(maps.Keys(entry.Scopes)) {
		resolved, err := ResolveSDKManagedPath(configDir, key)
		if err != nil {
			return "", false, err
		}
		if resolved != workspacePath {
			continue
		}
		if found {
			return "", false, fmt.Errorf("scope keys %q and %q resolve to %q; reconcile the scope records first", match, key, workspacePath)
		}
		match, found = key, true
	}
	if found {
		return match, true, nil
	}
	key, err := SDKManagedPathFor(configDir, workspacePath)
	return key, false, err
}

// SDKScopeSetting returns the JSON encoding of the setting that the scope of
// sdkName at workspacePath records under key, matched without regard to case.
// It returns nil when no scope resolves to workspacePath or the scope records
// no such setting, and fails when the scope records two settings whose names
// differ only in case. Callers must reconcile the config first.
func SDKScopeSetting(cfg *Config, configDir, sdkName, workspacePath, key string) ([]byte, error) {
	entry := cfg.SDKs[sdkName]
	scopeKey, found, err := SDKScopeKey(entry, configDir, workspacePath)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	settings := entry.Scopes[scopeKey].Settings
	names := slices.Sorted(maps.Keys(settings))
	for i, name := range names {
		for _, other := range names[i+1:] {
			if strings.EqualFold(name, other) {
				return nil, fmt.Errorf("SDK %q scope %q records settings %q, which all match %q; keep one in dagger.toml", sdkName, scopeKey, []string{name, other}, name)
			}
		}
	}
	for _, name := range names {
		if !strings.EqualFold(name, key) {
			continue
		}
		data, err := json.Marshal(settings[name])
		if err != nil {
			return nil, fmt.Errorf("SDK %q scope %q setting %q: %w", sdkName, scopeKey, name, err)
		}
		return data, nil
	}
	return nil, nil
}

// ModuleScopeLocalClients maps each module scope to the local client targets
// its SDK scopes declare, both as workspace-root-relative paths. Entries that
// do not resolve inside the workspace are left out.
func ModuleScopeLocalClients(cfg *Config, configDir string) map[string][]string {
	return moduleScopeClients(cfg, configDir, true)
}

// ModuleScopeGitClients maps each module scope, as a workspace-root-relative
// path, to the git client refs its SDK scopes declare, as written.
func ModuleScopeGitClients(cfg *Config, configDir string) map[string][]string {
	return moduleScopeClients(cfg, configDir, false)
}

func moduleScopeClients(cfg *Config, configDir string, local bool) map[string][]string {
	if cfg == nil {
		return nil
	}
	clients := map[string][]string{}
	for _, entry := range cfg.SDKs {
		for key, scope := range entry.Scopes {
			if !scope.IsModule {
				continue
			}
			modulePath, err := ResolveSDKManagedPath(configDir, key)
			if err != nil {
				continue
			}
			for _, target := range scope.Clients {
				if IsLocalRef(target, "") != local {
					continue
				}
				if local {
					if target, err = ResolveSDKManagedPath(configDir, target); err != nil {
						continue
					}
				}
				if slices.Contains(clients[modulePath], target) {
					continue
				}
				clients[modulePath] = append(clients[modulePath], target)
			}
		}
	}
	for _, targets := range clients {
		slices.Sort(targets)
	}
	return clients
}

// ReconcileSDKScopes merges compatible records for the same SDK and resolved
// workspace path. It retains the first key in sorted order. On conflict, cfg
// remains unchanged. Returned messages describe every reconciled record.
func ReconcileSDKScopes(cfg *Config, configDir string) ([]string, error) {
	if cfg == nil {
		return nil, nil
	}
	updated := maps.Clone(cfg.SDKs)
	var messages []string
	for _, sdkName := range slices.Sorted(maps.Keys(cfg.SDKs)) {
		entry := cfg.SDKs[sdkName]
		entry.Scopes = maps.Clone(entry.Scopes)
		keysByPath := map[string][]string{}
		for _, key := range slices.Sorted(maps.Keys(entry.Scopes)) {
			resolved, err := ResolveSDKManagedPath(configDir, key)
			if err != nil {
				return nil, fmt.Errorf("SDK %q scope %q: %w", sdkName, key, err)
			}
			previousKeys := keysByPath[resolved]
			keysByPath[resolved] = append(previousKeys, key)
			if len(previousKeys) == 0 {
				continue
			}
			previous := previousKeys[0]
			merged, conflicts := mergeSDKScopes(entry.Scopes[previous], entry.Scopes[key])
			if len(conflicts) > 0 {
				return nil, fmt.Errorf("SDK %q scope keys %q resolve to %q but conflict in %s; correct dagger.toml", sdkName, keysByPath[resolved], resolved, strings.Join(conflicts, ", "))
			}
			entry.Scopes[previous] = merged
			delete(entry.Scopes, key)
			messages = append(messages, fmt.Sprintf("SDK %q: reconciled scope keys %q and %q at %q; the next configuration write will retain %q", sdkName, previous, key, resolved, previous))
		}
		updated[sdkName] = entry
	}
	cfg.SDKs = updated
	return messages, nil
}

func mergeSDKScopes(first, second SDKScope) (SDKScope, []string) {
	var conflicts []string
	if first.IsModule != second.IsModule {
		conflicts = append(conflicts, "is-module")
	}
	if first.Name != "" && second.Name != "" && first.Name != second.Name {
		conflicts = append(conflicts, "name")
	}
	merged := first
	if merged.Name == "" {
		merged.Name = second.Name
	}
	merged.Settings = maps.Clone(first.Settings)
	for _, key := range slices.Sorted(maps.Keys(second.Settings)) {
		value := second.Settings[key]
		if previous, exists := merged.Settings[key]; exists && !reflect.DeepEqual(previous, value) {
			conflicts = append(conflicts, JoinConfigPath("settings", key))
			continue
		}
		if merged.Settings == nil {
			merged.Settings = map[string]any{}
		}
		merged.Settings[key] = value
	}
	merged.Clients = nil
	for _, target := range append(slices.Clone(first.Clients), second.Clients...) {
		if !slices.Contains(merged.Clients, target) {
			merged.Clients = append(merged.Clients, target)
		}
	}
	return merged, conflicts
}

// ParseConfigAt resolves and reconciles SDK scope paths once the workspace
// config directory is known. This only changes the in-memory configuration.
//
// Each call returns a copy of its own, but the same bytes in the same directory
// are parsed only once: a plan reads the config hundreds of times.
func ParseConfigAt(ctx context.Context, data []byte, configDir string) (*Config, error) {
	parsed, err := parsedConfigs.get(data, configDir, func() (*parsedConfig, error) {
		return parseConfigAt(data, configDir)
	})
	if parsed != nil {
		for _, warning := range parsed.warnings {
			slog.GlobalLogger(ctx, "dagger/workspace").Warn(warning)
		}
	}
	if err != nil {
		return nil, err
	}
	for _, message := range parsed.messages {
		slog.GlobalLogger(ctx, "dagger/workspace").Warn(message)
	}
	return copyConfig(parsed.cfg), nil
}

// parseConfigAt parses and reconciles a config, returning what to report along
// with it. When reconciling fails, the warnings found before it come back with
// the error.
func parseConfigAt(data []byte, configDir string) (*parsedConfig, error) {
	cfg, err := ParseConfig(data)
	if err != nil {
		return nil, err
	}
	warnings, err := CheckConfigFields(data, filepath.ToSlash(filepath.Join(configDir, ConfigFileName)))
	if err != nil {
		return nil, err
	}
	parsed := &parsedConfig{cfg: cfg, warnings: warnings}
	messages, err := ReconcileSDKScopes(cfg, configDir)
	if err != nil {
		return parsed, err
	}
	parsed.messages = messages
	return parsed, nil
}

// UpdateConfigBytesAt checks scope uniqueness at the configuration write
// boundary, including writes through the generic workspace config commands.
func UpdateConfigBytesAt(ctx context.Context, data []byte, cfg *Config, configDir string) ([]byte, error) {
	if err := reconcileSDKScopes(ctx, cfg, configDir); err != nil {
		return nil, err
	}
	return UpdateConfigBytes(data, cfg)
}

func reconcileSDKScopes(ctx context.Context, cfg *Config, configDir string) error {
	messages, err := ReconcileSDKScopes(cfg, configDir)
	if err != nil {
		return err
	}
	for _, message := range messages {
		slog.GlobalLogger(ctx, "dagger/workspace").Warn(message)
	}
	return nil
}
