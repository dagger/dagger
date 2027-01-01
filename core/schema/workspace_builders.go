package schema

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	telemetry "github.com/dagger/otel-go"
)

type stagedWorkspaceConfig struct {
	Config     *workspace.Config
	Data       []byte
	ConfigDir  string
	ConfigFile string
}

type workspaceConfigMutationPolicy int

const (
	workspaceConfigMustExist workspaceConfigMutationPolicy = iota
	workspaceConfigInitIfMissing
)

func (s *workspaceSchema) loadWorkspaceConfigForOverlay(
	ctx context.Context,
	ws *core.Workspace,
	policy workspaceConfigMutationPolicy,
	here bool,
) (*stagedWorkspaceConfig, error) {
	if ws == nil {
		return nil, fmt.Errorf("workspace is required")
	}
	if ws.CompatWorkspace() != nil {
		return nil, fmt.Errorf("workspace is using legacy dagger.json config; run dagger workspace migrate first")
	}

	configDir := workspaceConfigDirectoryForWrite(ws, here)
	if ws.ConfigFile != "" && (!here || workspaceSameConfigDirectory(ws, workspaceConfigDirectoryForWrite(ws, true))) {
		configFile, err := workspaceConfigFile(ws)
		if err != nil {
			return nil, err
		}
		data, err := readConfigBytes(ctx, ws)
		if err != nil {
			return nil, err
		}
		cfg, err := workspace.ParseConfigAt(ctx, data, filepath.Dir(configFile))
		if err != nil {
			return nil, err
		}
		if cfg.Modules == nil {
			cfg.Modules = map[string]workspace.ModuleEntry{}
		}
		return &stagedWorkspaceConfig{
			Config:     cfg,
			Data:       data,
			ConfigDir:  filepath.Dir(configFile),
			ConfigFile: configFile,
		}, nil
	}

	if policy == workspaceConfigMustExist {
		return nil, fmt.Errorf("no dagger.toml found in workspace")
	}

	configFile := cleanWorkspaceRelPath(filepath.Join(configDir, workspace.ConfigFileName))
	cfg, err := workspace.ParseConfig([]byte(initialWorkspaceConfig))
	if err != nil {
		return nil, err
	}
	if cfg.Modules == nil {
		cfg.Modules = map[string]workspace.ModuleEntry{}
	}
	return &stagedWorkspaceConfig{
		Config:     cfg,
		Data:       []byte(initialWorkspaceConfig),
		ConfigDir:  cleanWorkspaceRelPath(configDir),
		ConfigFile: configFile,
	}, nil
}

func effectiveWorkspaceConfig(
	ctx context.Context,
	ws *core.Workspace,
	cfg *workspace.Config,
) (*workspace.Config, error) {
	applied, err := workspace.ApplyUserOverlay(cfg, ws.UserConfigOverlay())
	if err != nil {
		return nil, err
	}
	envName, ok := selectedWorkspaceEnv(ctx, ws)
	if !ok {
		return applied, nil
	}
	return workspace.ApplyEnvOverlay(applied, envName)
}

func (s *workspaceSchema) stageWorkspaceConfigBytes(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	staged *stagedWorkspaceConfig,
	data []byte,
) (dagql.ObjectResult[*core.Workspace], error) {
	return s.stageWorkspaceConfigAndLock(ctx, parent, staged, data, nil)
}

func (s *workspaceSchema) stageWorkspaceConfigAndLock(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	staged *stagedWorkspaceConfig,
	data []byte,
	lock *workspaceOverlayLock,
) (dagql.ObjectResult[*core.Workspace], error) {
	// Generic config writes can introduce equivalent scope keys. Reconcile
	// them at the shared write boundary before staging any filesystem change.
	cfg, err := workspace.ParseConfig(data)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	data, err = workspace.UpdateConfigBytesAt(ctx, data, cfg, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	lockPath, lockData, lockChanged, err := lock.updatedFile()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	configPath := filepath.ToSlash(staged.ConfigFile)
	touched := []string{configPath}
	if lockChanged {
		touched = append(touched, filepath.ToSlash(lockPath))
	}
	return s.overlayEdit(ctx, parent, touched, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		updated, err := workspaceWithFile(ctx, dag, base, configPath, data)
		if err != nil {
			return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("stage workspace config update: %w", err)
		}
		if lockChanged {
			updated, err = workspaceWithFile(ctx, dag, updated, filepath.ToSlash(lockPath), lockData)
			if err != nil {
				return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("stage workspace lock update: %w", err)
			}
		}
		return updated, nil
	}, func(ws *core.Workspace) {
		setWorkspaceConfigSelection(ws, staged.ConfigDir)
	})
}

func (s *workspaceSchema) withConfigValue(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceConfigValueArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigInitIfMissing, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	writeKey := args.Key
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok && !isExplicitEnvConfigKey(args.Key) {
		writeKey, err = envScopedConfigKey(staged.Config, envName, args.Key, workspaceConfigInitIfMissing)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}

	var updated []byte
	switch {
	case args.Values.Valid:
		if args.Value != "" {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("value and values are mutually exclusive")
		}
		elements := make([]string, 0, len(args.Values.Value))
		for _, v := range args.Values.Value {
			elements = append(elements, v.String())
		}
		updated, err = workspace.WriteConfigValues(staged.Data, writeKey, elements)
	default:
		// A value written to a module setting stores in the setting's type,
		// so raw config writes and API calls agree with what
		// `dagger module settings` produces.
		if moduleName, hint, ok := s.settingHintForKey(ctx, parent.Self(), staged, writeKey); ok {
			updated, err = writeSettingValue(staged.Data, writeKey, moduleName, hint, args.Value)
		} else {
			updated, err = workspace.WriteConfigValue(staged.Data, writeKey, args.Value)
		}
	}
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.stageWorkspaceConfigBytes(ctx, parent, staged, updated)
}

func (s *workspaceSchema) withoutConfigValue(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceConfigKeyArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigMustExist, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	unsetKey := args.Key
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok && !isExplicitEnvConfigKey(args.Key) {
		unsetKey, err = envScopedConfigKey(staged.Config, envName, args.Key, workspaceConfigMustExist)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}

	updated, err := workspace.DeleteConfigValue(staged.Data, unsetKey)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, unsetIncludedValueError(ctx, parent.Self(), staged, unsetKey, err)
	}
	return s.stageWorkspaceConfigBytes(ctx, parent, staged, updated)
}

// unsetIncludedValueError names the include when the key being unset is one the
// workspace inherits rather than one it set. Unsetting only ever edits the
// local file, and an inherited value has nothing local to remove — "key is not
// set" is true but says nothing about where the value the user sees came from.
func unsetIncludedValueError(
	ctx context.Context,
	ws *core.Workspace,
	staged *stagedWorkspaceConfig,
	key string,
	cause error,
) error {
	if len(staged.Config.Include) == 0 {
		return cause
	}
	// A key the local file does spell out was not refused for being inherited —
	// unsetting a protected key such as modules.<name>.source fails with the
	// entry right there in dagger.toml.
	if _, err := workspace.ReadConfigValue(staged.Data, key); err == nil {
		return cause
	}
	effective, err := readWorkspaceConfig(ctx, ws)
	if err != nil {
		// An include that cannot be read is the answer, not a reason to fall
		// back to reporting the key as unset.
		return err
	}
	if _, err := workspace.ReadConfigValue(workspace.SerializeConfig(effective), key); err != nil {
		return cause
	}
	return fmt.Errorf(
		"%w: it comes from the included config %q, which can be overridden here but not unset",
		cause, staged.Config.Include[0].Source,
	)
}

func (s *workspaceSchema) withConfigEnv(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceConfigEnvArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	if args.Name == "" {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("environment name is required")
	}
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigInitIfMissing, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if !workspace.EnsureEnv(staged.Config, args.Name) {
		return parent, nil
	}
	updated, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.stageWorkspaceConfigBytes(ctx, parent, staged, updated)
}

func (s *workspaceSchema) withoutConfigEnv(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceConfigEnvArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	if args.Name == "" {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("environment name is required")
	}
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigMustExist, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if err := workspace.RemoveEnv(staged.Config, args.Name); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	updated, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.stageWorkspaceConfigBytes(ctx, parent, staged, updated)
}

type workspaceModuleInstallArgs struct {
	Ref  string
	Name string `default:""`
	Here bool   `default:"false"`
}

func (s *workspaceSchema) withModule(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceModuleInstallArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return s.withModuleInstall(ctx, parent, workspaceInstallArgs{
		Ref:  args.Ref,
		Name: args.Name,
		Here: args.Here,
	})
}

func (s *workspaceSchema) withModuleInstall(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceInstallArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigInitIfMissing, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	// Check existing requests before fetching the source. Reinstalling does not
	// change versions, even when the requested new version cannot be fetched.
	installed := staged.Config.Modules
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok {
		installed = map[string]workspace.ModuleEntry{}
		for name, entry := range staged.Config.Env[envName].Modules {
			if entry.Source != "" {
				installed[name] = workspace.ModuleEntry{Source: entry.Source, Pin: entry.Pin}
			}
		}
	}
	configDir, cwd := moduleSelectionDirectories(parent.Self(), staged.ConfigDir)
	name := args.Name
	if name == "" {
		if selection, err := workspace.SelectModule(installed, configDir, cwd, args.Ref, true); err == nil {
			name = selection.Name
		}
	}
	if entry, ok := installed[name]; ok &&
		workspace.ModuleSourceIdentity(entry.Source, configDir) == workspace.ModuleSourceIdentity(args.Ref, cwd) {
		if !workspace.SameModuleRequest(entry.Source, configDir, args.Ref, cwd) {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("module %q is already installed from %q; use dagger mod update %s --version VERSION to change its version", name, entry.Source, name)
		}
		if !args.AsSdk {
			return parent, nil
		}
	}
	selected, overlayLock, err := s.prepareWorkspaceOverlayLock(ctx, parent.Self(), staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	lookupCtx := core.WithWorkspaceLookupLockOverride(ctx, overlayLock.Lock)
	resolved, err := s.resolveWorkspaceInstallForOverlay(lookupCtx, selected, args.Ref, args.Name, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if !args.AsSdk {
		if sdkName, ok := workspace.SDKNameForModule(staged.Config, resolved.Name); ok {
			// A reinstall preserves the SDK's explicit workspace name.
			args.AsSdk = true
			args.AsSdkName = sdkName
		} else {
			isSDK, err := detectWorkspaceSDKCapabilities(lookupCtx, resolved.ModuleSource)
			if err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			if isSDK {
				args.AsSdk = true
			}
		}
	}

	var plan workspaceInstallConfigPlan
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok {
		plan, err = planWorkspaceEnvInstallConfig(staged.Config, envName, args, resolved.Name, resolved.ConfigSource)
	} else {
		plan, err = planWorkspaceInstallConfig(staged.Config, args, resolved.Name, resolved.ConfigSource)
	}
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if !plan.Changed {
		_, _, lockChanged, err := overlayLock.updatedFile()
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		if !lockChanged {
			return parent, nil
		}
		return s.stageWorkspaceConfigAndLock(ctx, parent, staged, staged.Data, overlayLock)
	}
	updated, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.stageWorkspaceConfigAndLock(ctx, parent, staged, updated, overlayLock)
}

type workspaceSDKInstallArgs struct {
	Ref       string
	Name      string `default:""`
	Here      bool   `default:"false"`
	AsSdkName string `default:""`
}

func (s *workspaceSchema) withSDK(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceSDKInstallArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	// Reject before the ref is resolved and fetched; the plan keeps the same
	// check as a backstop for other callers.
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("SDKs cannot be installed in env %q; install SDKs in the base workspace config", envName)
	}
	return s.withModuleInstall(ctx, parent, workspaceInstallArgs{
		Ref:       args.Ref,
		Name:      args.Name,
		Here:      args.Here,
		AsSdk:     true,
		AsSdkName: args.AsSdkName,
	})
}

type workspaceUninstallArgs struct {
	Name string
	Here bool `default:"false"`
}

func (s *workspaceSchema) withoutModule(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceUninstallArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	if args.Name == "" {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("module name is required")
	}

	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigMustExist, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	modules := staged.Config.Modules
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok {
		effective, err := workspace.ApplyEnvOverlay(staged.Config, envName)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		modules = effective.Modules
	}
	configDir, cwd := moduleSelectionDirectories(parent.Self(), staged.ConfigDir)
	selection, err := workspace.SelectModule(modules, configDir, cwd, args.Name, false)
	if err != nil {
		// A module the include provides is absent from the local config, so
		// selection misses it. Say where it comes from rather than that it is
		// not installed.
		return dagql.ObjectResult[*core.Workspace]{}, uninstallUnavailableError(ctx, parent.Self(), staged, args.Name, err)
	}
	args.Name = selection.Name
	if envName, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok {
		if _, installed := staged.Config.Modules[args.Name]; installed {
			if _, isSDK := workspace.SDKNameForModule(staged.Config, args.Name); isSDK {
				return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("SDKs are not env-scoped; uninstall SDKs in the base workspace config")
			}
		}
		return s.withoutEnvModule(ctx, parent, staged, envName, args.Name)
	}
	entry, ok := staged.Config.Modules[args.Name]
	overridesIncluded := false
	if ok && entry.Source == "" {
		overridesIncluded, err = workspaceIncludeProvidesModule(ctx, parent.Self(), staged, args.Name)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}
	if overridesIncluded {
		// A source-less entry only overrides a module an include provides:
		// removing it drops those overrides and the inherited module comes
		// back. There is no local module directory to remove with it.
		delete(staged.Config.Modules, args.Name)
		updated, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		return s.stageWorkspaceConfigBytes(ctx, parent, staged, updated)
	}
	if !ok || entry.Source == "" {
		return dagql.ObjectResult[*core.Workspace]{}, uninstallUnavailableError(ctx, parent.Self(), staged, args.Name, nil)
	}

	// Keep the SDK scope; only record the name it inferred from this install.
	if err := workspace.PreserveInferredScopeNames(staged.Config, staged.ConfigDir, func(installed string) bool {
		return installed == args.Name
	}); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if sdkName, isSDK := workspace.SDKNameForModule(staged.Config, args.Name); isSDK {
		delete(staged.Config.SDKs, sdkName)
	}
	delete(staged.Config.Modules, args.Name)
	updatedConfig, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	configPath := filepath.ToSlash(staged.ConfigFile)
	return s.overlayEdit(ctx, parent, []string{configPath}, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		updatedRoot, err := workspaceWithFile(ctx, dag, base, configPath, updatedConfig)
		if err != nil {
			return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("stage workspace config update: %w", err)
		}
		return updatedRoot, nil
	}, func(ws *core.Workspace) {
		setWorkspaceConfigSelection(ws, staged.ConfigDir)
	})
}

// uninstallUnavailableError explains why a module cannot be uninstalled here.
// A module an included config provides is not installed by this config, so
// there is nothing local to remove.
func uninstallUnavailableError(
	ctx context.Context,
	ws *core.Workspace,
	staged *stagedWorkspaceConfig,
	name string,
	cause error,
) error {
	provided, err := workspaceIncludeProvidesModule(ctx, ws, staged, name)
	if err != nil {
		return err
	}
	if !provided {
		if cause != nil {
			return cause
		}
		return fmt.Errorf("module %q is not installed in the workspace", name)
	}
	return fmt.Errorf(
		"module %q comes from the included config %q and cannot be uninstalled here",
		name, staged.Config.Include[0].Source,
	)
}

// workspaceIncludeProvidesModule reports whether an included config supplies
// name, which is what tells an override apart from an install and a missing
// module apart from an inherited one.
//
// A failure to read the effective config is returned rather than answered as
// "no": an unreachable or invalid include would otherwise be reported as the
// module simply not being installed.
func workspaceIncludeProvidesModule(
	ctx context.Context,
	ws *core.Workspace,
	staged *stagedWorkspaceConfig,
	name string,
) (bool, error) {
	if len(staged.Config.Include) == 0 {
		return false, nil
	}
	effective, err := readWorkspaceConfig(ctx, ws)
	if err != nil {
		return false, err
	}
	_, provided := effective.Modules[name]
	return provided, nil
}

// withoutEnvModule removes a module from the selected env's overlay only; the
// base config is never touched under an env selection. Removal is env-strict
// like unsets: the env must exist, and the module must be *installed* by it,
// i.e. its overlay entry carries a source. A settings-only overlay entry does
// not install anything, so it is cleared with `settings --unset`, not uninstall.
//
// Uninstalling removes the install aspect only: when the entry also carries
// settings and the base config still installs the module, the entry is kept as
// a settings-only overlay so the env's overrides survive. Without a base
// module those settings would apply to nothing, so the entry goes entirely.
func (s *workspaceSchema) withoutEnvModule(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	staged *stagedWorkspaceConfig,
	envName string,
	name string,
) (dagql.ObjectResult[*core.Workspace], error) {
	env, ok := staged.Config.Env[envName]
	if !ok {
		return dagql.ObjectResult[*core.Workspace]{}, workspace.NewUndefinedEnvError(staged.Config, envName)
	}
	entry, ok := env.Modules[name]
	if !ok || entry.Source == "" {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("module %q is not installed in env %q", name, envName)
	}
	_, baseInstalled := staged.Config.Modules[name]
	if len(entry.Settings) > 0 && baseInstalled {
		env.Modules[name] = workspace.EnvModuleOverlay{Settings: entry.Settings}
	} else {
		delete(env.Modules, name)
		if len(env.Modules) == 0 {
			env.Modules = nil
		}
	}
	staged.Config.Env[envName] = env
	updated, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.stageWorkspaceConfigBytes(ctx, parent, staged, updated)
}

func (s *workspaceSchema) withoutSDK(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceUninstallArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	if _, ok := selectedWorkspaceEnv(ctx, parent.Self()); ok {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("SDKs are not env-scoped; uninstall SDKs in the base workspace config")
	}
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, parent.Self(), workspaceConfigMustExist, args.Here)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	sdkName, _, _, err := installedSDKSource(staged.Config, args.Name)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	args.Name = staged.Config.SDKs[sdkName].Module
	return s.withoutModule(ctx, parent, args)
}

// workspaceWithFile overlays one workspace-root-relative file onto dir.
func workspaceWithFile(
	ctx context.Context,
	dag *dagql.Server,
	dir dagql.ObjectResult[*core.Directory],
	path string,
	contents []byte,
) (dagql.ObjectResult[*core.Directory], error) {
	var out dagql.ObjectResult[*core.Directory]
	err := dag.Select(ctx, dir, &out, dagql.Selector{
		Field: "withNewFile",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String(path)},
			{Name: "contents", Value: dagql.String(contents)},
			{Name: "permissions", Value: dagql.Int(0o644)},
		},
	})
	return out, err
}

func (s *workspaceSchema) workspaceWithChangeset(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	changes dagql.ObjectResult[*core.Changeset],
) (dagql.ObjectResult[*core.Workspace], error) {
	if changes.Self() == nil {
		return parent, nil
	}
	changesID, err := changes.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	touched, err := changesetTouchedPaths(ctx, changes.Self())
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.overlayEdit(ctx, parent, touched, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withChanges",
			Args: []dagql.NamedInput{
				{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)},
			},
		})
		return updated, err
	}, nil)
}

type workspaceLockUpdateArgs struct {
	NoGenerate bool `default:"false"`
}

type workspaceSelectedLockUpdateArgs struct {
	NoGenerate bool     `default:"false"`
	Selectors  []string `default:"[]"`
}

type workspaceLockEntriesArgs struct {
	Selectors []string `default:"[]"`
}

func (s *workspaceSchema) lockEntries(
	ctx context.Context,
	ws *core.Workspace,
	args workspaceLockEntriesArgs,
) ([]dagql.String, error) {
	operationCtx := ctx
	var err error
	if ws.ClientID != "" {
		operationCtx, err = s.withWorkspaceClientContext(ctx, ws)
		if err != nil {
			return nil, fmt.Errorf("workspace client context: %w", err)
		}
	}
	lock, err := s.readWorkspaceLockForOverlay(operationCtx, ws)
	if err != nil {
		return nil, err
	}
	entries, err := core.SelectWorkspaceLockEntries(lock, args.Selectors)
	if err != nil {
		return nil, err
	}
	selectors := make([]dagql.String, len(entries))
	for i, entry := range entries {
		selectors[i] = dagql.String(core.WorkspaceLockEntrySelector(entry))
	}
	return selectors, nil
}

func (s *workspaceSchema) withUpdatedLock(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceLockUpdateArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return s.withUpdatedLockEntries(ctx, parent, args.NoGenerate, nil)
}

func (s *workspaceSchema) withSelectedUpdatedLock(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceSelectedLockUpdateArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return s.withUpdatedLockEntries(ctx, parent, args.NoGenerate, args.Selectors)
}

func (s *workspaceSchema) withUpdatedLockEntries(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	noGenerate bool,
	selectors []string,
) (dagql.ObjectResult[*core.Workspace], error) {
	ws := parent.Self()
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, ws, workspaceConfigMustExist, false)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	operationCtx := ctx
	if ws.ClientID != "" {
		operationCtx, err = s.withWorkspaceClientContext(ctx, ws)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("workspace client context: %w", err)
		}
	}

	lock, err := s.readWorkspaceLockForOverlay(operationCtx, ws)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	query, err := core.CurrentQuery(operationCtx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	refreshCtx, refreshSpan := core.Tracer(operationCtx).Start(operationCtx, "update lock entries", telemetry.Reveal())
	// The update loop writes refreshed values itself. Keep the lock visible to
	// credential discovery, but make nested resolver calls ignore stale pins
	// and avoid writing entries of their own.
	entries, err := core.UpdateWorkspaceLockEntries(core.WithWorkspaceLookupLockRefresh(refreshCtx), query, lock, selectors)
	if err == nil {
		// The modules whose functions are in the lock load as its refreshed
		// entries pin them.
		err = core.UpdateLockedFunctionEntries(core.WithWorkspaceLookupLockOverride(refreshCtx, lock), lock, entries,
			func(ctx context.Context, address string) (dagql.ObjectResult[*core.Module], error) {
				return s.lockedFunctionModule(ctx, parent, address)
			})
	}
	telemetry.EndWithCause(refreshSpan, &err)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update workspace lock: %w", err)
	}

	changes, err := s.workspaceLockChangeset(operationCtx, ws, lock)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	updated, err := s.workspaceWithChangeset(operationCtx, parent, changes)
	if err != nil || noGenerate {
		return updated, err
	}
	selections, err := selectSDKModuleClients(staged, cleanWorkspaceRelPath(ws.Cwd), sdkModuleClientUpdateArgs{All: true})
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.generateSDKModuleClientSelections(ctx, updated, staged, selections)
}

// lockedFunctionModule loads the module that entries of the workspace's lock
// have the address of. It fails with core.ErrUnsupportedLockEntry if that is of a
// directory of the workspace that holds no module any more.
func (s *workspaceSchema) lockedFunctionModule(
	ctx context.Context,
	ws dagql.ObjectResult[*core.Workspace],
	address string,
) (mod dagql.ObjectResult[*core.Module], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return mod, err
	}
	src, err := s.resolveClientTargetModule(ctx, ws, address)
	if err != nil {
		kind, ok := moduleAddressKind(address)
		if !ok || kind == core.ModuleSourceKindLocal && lacksModule(ctx, srv, ws, address) {
			return mod, fmt.Errorf("%w: %w", core.ErrUnsupportedLockEntry, err)
		}
		return mod, err
	}
	err = srv.Select(ctx, src, &mod, dagql.Selector{Field: "asModule"})
	return mod, err
}

// lacksModule is whether the directory dir of the workspace, from its root, is
// known to hold no module.
func lacksModule(ctx context.Context, srv *dagql.Server, ws dagql.ObjectResult[*core.Workspace], dir string) bool {
	var src dagql.ObjectResult[*core.ModuleSource]
	err := srv.Select(ctx, ws, &src, dagql.Selector{
		Field: "moduleSource",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String(filepath.ToSlash(filepath.Join("/", dir)))},
			{Name: "allowNotExists", Value: dagql.Boolean(true)},
		},
	})
	return err == nil && !src.Self().ConfigExists
}

type workspaceModuleUpdateArgs struct {
	Names   []string `default:"[]"`
	Version string   `default:""`
	Source  string   `default:""`
}

func moduleSelectionDirectories(ws *core.Workspace, configDir string) (string, string) {
	cwd := cleanWorkspaceRelPath(ws.Cwd)
	if root, local := ws.LocalSourceHostPath(); local {
		return filepath.ToSlash(filepath.Join(root, configDir)), filepath.ToSlash(filepath.Join(root, cwd))
	}
	return configDir, cwd
}

func (s *workspaceSchema) withUpdatedModules(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceModuleUpdateArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	ws := parent.Self()
	staged, err := s.loadWorkspaceConfigForOverlay(ctx, ws, workspaceConfigMustExist, false)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	effective := staged.Config
	if envName, ok := selectedWorkspaceEnv(ctx, ws); ok {
		effective, err = workspace.ApplyEnvOverlay(effective, envName)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}

	configDir, cwd := moduleSelectionDirectories(ws, staged.ConfigDir)
	modules, err := workspace.SelectModuleUpdates(effective.Modules, configDir, cwd, args.Names, args.Version, args.Source)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	operationCtx := ctx
	if ws.ClientID != "" {
		operationCtx, err = s.withWorkspaceClientContext(ctx, ws)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("workspace client context: %w", err)
		}
	}
	selected, overlayLock, err := s.prepareWorkspaceOverlayLock(operationCtx, ws, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	refreshed := workspace.NewLock()
	refreshCtx := core.WithWorkspaceLookupLockOverride(operationCtx, refreshed)
	moduleSources := make([]string, 0, len(modules))
	for _, module := range modules {
		name, entry := module.Name, module.Entry
		moduleSources = append(moduleSources, workspace.ResolveModuleEntrySource(staged.ConfigDir, entry.Source))
		if module.Version != "" || args.Source != "" {
			if _, envSelected := selectedWorkspaceEnv(ctx, ws); envSelected {
				if _, isSDK := workspace.SDKNameForModule(staged.Config, name); isSDK {
					return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("SDKs are not env-scoped; update SDK sources in the base workspace config")
				}
			}
			if args.Source != "" {
				// Resolve like install: a local path is relative to the
				// workspace cwd and is recorded relative to the config.
				source, configSource, err := s.resolveWorkspaceInstallSource(refreshCtx, selected, args.Source, staged.ConfigDir)
				if err != nil {
					return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update module %q: %w", name, err)
				}
				if !source.Self().ConfigExists {
					return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update module %q: ref %q does not point to an initialized module", name, args.Source)
				}
				if _, isSDK := workspace.SDKNameForModule(staged.Config, name); isSDK {
					implements, err := detectWorkspaceSDKCapabilities(refreshCtx, source)
					if err != nil {
						return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update module %q: %w", name, err)
					}
					if !implements {
						return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update module %q: ref %q does not implement the SDK interface", name, args.Source)
					}
				}
				entry.Source = filepath.ToSlash(configSource)
			} else {
				entry.Source, err = workspace.ModuleSourceWithVersion(entry.Source, module.Version)
				if err != nil {
					return dagql.ObjectResult[*core.Workspace]{}, err
				}
			}
			// A pin on the old request cannot constrain the replacement request.
			entry.Pin = ""
			if envName, ok := selectedWorkspaceEnv(ctx, ws); ok {
				env := staged.Config.Env[envName]
				if env.Modules == nil {
					env.Modules = map[string]workspace.EnvModuleOverlay{}
				}
				overlay := env.Modules[name]
				overlay.Source, overlay.Pin = entry.Source, ""
				env.Modules[name] = overlay
				staged.Config.Env[envName] = env
			} else {
				staged.Config.Modules[name] = entry
			}
			moduleSources = append(moduleSources, workspace.ResolveModuleEntrySource(staged.ConfigDir, entry.Source))
		}
		// A new source was fetched and checked when it was resolved.
		if args.Source != "" || workspace.IsLocalRef(entry.Source, entry.Pin) {
			continue
		}
		source, _, err := s.resolveWorkspaceInstallSource(refreshCtx, selected, entry.Source, staged.ConfigDir)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update module %q: %w", name, err)
		}
		if !source.Self().ConfigExists {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("update module %q: ref %q does not point to an initialized module", name, entry.Source)
		}
	}
	if err := overlayLock.Lock.Merge(refreshed); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("merge refreshed module lock entries: %w", err)
	}

	configBytes, err := workspace.UpdateConfigBytesAt(ctx, staged.Data, staged.Config, staged.ConfigDir)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	updated, err := s.stageWorkspaceConfigAndLock(operationCtx, parent, staged, configBytes, overlayLock)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	selections, err := selectSDKModuleClientsForModuleSources(staged, moduleSources)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.generateSDKModuleClientSelections(ctx, updated, staged, selections)
}
