package schema

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/dotenv"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

const dotEnvFileName = ".env"

// hostSecretSchemes read a file, the keyring or the CLI config of the host, or
// run a command on it. dagger.toml is committed, so a reference there would do
// that on every host that uses the workspace.
var hostSecretSchemes = []string{"file", "cmd", "libsecret", "llmconfig"}

// dotEnvTarget is an argument of an installed module that variables of the
// migrated .env set.
type dotEnvTarget struct {
	core.UserDefaultTarget
	module   string
	names    []string
	input    string
	conflict bool
	expands  bool
	// shadowed marks an argument that the module's own .env would set after
	// the migration: a function argument that it also sets, as the root .env
	// overrode it and a schema-overlay default does not, or any constructor
	// argument once it sets one, as the runtime stops reading .env for the
	// constructor of a module with settings.
	shadowed bool
	// hidden marks a constructor argument that the legacy runtime never read
	// from .env, because the module has settings.
	hidden bool
	entry  workspace.SchemaOverlayEntry
	// reason is why the target stays in .env, or empty when it migrates.
	reason string
}

// dotEnvModule is a module that the legacy runtime gives the root .env to.
type dotEnvModule struct {
	name  string
	entry workspace.ModuleEntry
	// load returns the module and the contents of its own .env, if any.
	load func() (*core.Module, []byte, error)
}

// dotEnvPlan is the workspace config with the migrated defaults, and the
// report lines of the variables that moved, that had no effect, and that stay.
type dotEnvPlan struct {
	config              []byte
	moved, hidden, kept []string
}

// migrateDotEnv moves the user defaults of the .env next to a migrated root
// dagger.json into dagger.toml, and removes .env once all of them moved.
func (s *workspaceSchema) migrateDotEnv(ctx context.Context, ws *core.Workspace, stage *workspaceMigrationStage) error {
	legacy := stage.legacyConfigs[workspace.LegacyModuleConfigFileName]
	if stage.configPath != workspace.ConfigFileName || legacy == nil {
		return nil
	}
	envDir, err := s.resolveRootfs(ctx, ws, ".", core.CopyFilter{Include: []string{dotEnvFileName}}, false)
	if err != nil {
		return err
	}
	if exists, err := workspaceMigrationPathExists(ctx, envDir, dotEnvFileName); err != nil || !exists {
		return err
	}
	config, err := core.DirectoryReadFile(ctx, stage.staged, workspace.ConfigFileName)
	if err != nil {
		return err
	}
	plan := &dotEnvPlan{config: config}
	// A .env that is a link is not read, as its target may be outside the
	// workspace.
	if contents, err := core.DirectoryReadFile(ctx, envDir, dotEnvFileName); err != nil {
		plan.kept = []string{"Dagger reads only a regular `.env` file, so all of it stays"}
	} else {
		mods, srv, err := s.dotEnvModules(ctx, ws, stage, legacy, config)
		if err != nil {
			return err
		}
		if plan, err = planDotEnv(ctx, srv, config, contents, mods); err != nil {
			return err
		}
	}
	if len(plan.moved)+len(plan.hidden)+len(plan.kept) == 0 {
		return nil
	}

	step := &core.WorkspaceMigrationStep{
		Code:        "legacy-dotenv",
		Description: "Moved .env defaults to dagger.toml",
	}
	if len(plan.moved) > 0 {
		step.Warnings = append(step.Warnings, "moved values from .env, which is usually untracked, to dagger.toml, which is committed: check them before you commit")
	}
	if len(plan.kept) > 0 {
		step.Warnings = append(step.Warnings, fmt.Sprintf("some .env variables did not migrate, so .env stays; see %s", workspaceMigrationReportPath))
		return stage.commitLegacyDefaults(ctx, plan.config, dotEnvReport(plan), "migrate .env defaults", step)
	}
	envID, err := envDir.ID()
	if err != nil {
		return err
	}
	// The migration changeset removes .env only if its base holds the file.
	for _, root := range []*dagql.ObjectResult[*core.Directory]{&stage.base, &stage.staged} {
		if *root, err = workspaceMigrationSelectDirectory(ctx, *root, "withDirectory", []dagql.NamedInput{
			{Name: "path", Value: dagql.String("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](envID)},
		}); err != nil {
			return err
		}
	}
	return stage.commitLegacyDefaults(ctx, plan.config, "", "migrate .env defaults", step, dotEnvFileName)
}

// dotEnvModules loads, on demand, the types and the own .env of each module
// that legacy, the root dagger.json, gives the root .env to.
func (s *workspaceSchema) dotEnvModules(ctx context.Context, ws *core.Workspace, stage *workspaceMigrationStage, legacy *modules.ModuleConfig, config []byte) ([]dotEnvModule, *dagql.Server, error) {
	cfg, err := workspace.ParseConfig(config)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate %s: %w", stage.configPath, err)
	}
	introspectCtx, srv, err := workspaceSettingsHintIntrospectionContext(ctx, ws)
	if err != nil {
		return nil, nil, err
	}
	var mods []dotEnvModule
	for _, name := range dotEnvModuleNames(legacy, cfg) {
		entry := cfg.Modules[name]
		mods = append(mods, dotEnvModule{name: name, entry: entry, load: func() (*core.Module, []byte, error) {
			mod, err := introspectWorkspaceModule(introspectCtx, srv, ws, ".", entry.Source)
			if err != nil || entry.Source == "." || !workspace.IsLocalRef(entry.Source, "") {
				return mod, nil, err
			}
			dir := workspace.ResolveModuleEntrySource(".", entry.Source)
			if filepath.IsAbs(dir) {
				return mod, nil, nil
			}
			ownDir, err := s.resolveRootfs(ctx, ws, dir, core.CopyFilter{Include: []string{dotEnvFileName}}, false)
			if err != nil {
				return nil, nil, err
			}
			if exists, err := workspaceMigrationPathExists(ctx, ownDir, dotEnvFileName); err != nil || !exists {
				return mod, nil, err
			}
			own, err := core.DirectoryReadFile(ctx, ownDir, dotEnvFileName)
			return mod, own, err
		}})
	}
	return mods, srv, nil
}

// dotEnvModuleNames are the installed modules that the legacy runtime gives
// the root .env to: the toolchains and the blueprint of the root dagger.json,
// and the module of its own source.
func dotEnvModuleNames(legacy *modules.ModuleConfig, cfg *workspace.Config) []string {
	var names []string
	for _, tc := range legacy.Toolchains {
		if tc != nil {
			names = append(names, tc.Name)
		}
	}
	if legacy.Blueprint != nil {
		names = append(names, legacy.Blueprint.Name)
	}
	for name, entry := range cfg.Modules {
		if entry.Source == "." {
			names = append(names, name)
		}
	}
	return slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(names))), func(name string) bool {
		_, ok := cfg.Modules[name]
		return !ok
	})
}

// planDotEnv migrates contents, the root .env, into config: each variable sets
// the arguments of modules that the legacy runtime sets with it, so the
// migrated workspace calls functions with the same defaults.
func planDotEnv(ctx context.Context, dag *dagql.Server, config, contents []byte, mods []dotEnvModule) (*dotEnvPlan, error) {
	plan := &dotEnvPlan{config: config}
	inputs, raw, ok := parseDotEnv(contents)
	if !ok {
		plan.kept = []string{"Dagger cannot parse a line of `.env`, so all of it stays"}
		return plan, nil
	}
	names := slices.Sorted(maps.Keys(inputs))

	// reasons holds why each variable stays, or "" once it sets an argument.
	reasons := map[string]string{}
	stay := func(name, reason string) {
		if reasons[name] == "" {
			reasons[name] = reason
		}
	}
	var targets []*dotEnvTarget
	for _, module := range mods {
		var candidates []string
		for _, name := range names {
			defaults, err := dotEnvModuleDefaults(ctx, name, module.entry, module.name)
			if err != nil {
				return nil, err
			}
			if defaults.Len() > 0 {
				candidates = append(candidates, name)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		mod, own, err := module.load()
		if err != nil {
			for _, name := range candidates {
				stay(name, fmt.Sprintf("Dagger cannot inspect module `%s`", module.name))
			}
			continue
		}
		ownInputs, _, ok := parseDotEnv(own)
		if !ok {
			for _, name := range candidates {
				stay(name, fmt.Sprintf("Dagger cannot parse the own `.env` of module `%s`", module.name))
			}
			continue
		}
		moduleTargets, err := dotEnvModuleTargets(ctx, mod, module, names, inputs, raw, slices.Collect(maps.Keys(ownInputs)))
		if err != nil {
			return nil, err
		}
		convertDotEnvTargets(dag, mod, moduleTargets, len(module.entry.Settings) > 0)
		targets = append(targets, moduleTargets...)
	}

	for _, t := range targets {
		if t.reason == "" && !t.hidden {
			var err error
			if t.Function == nil {
				plan.config, err = workspace.WriteConfigTypedValue(plan.config, workspaceSettingConfigKey(t.module, t.Arg.Name), t.entry.DefaultValue)
			} else {
				plan.config, err = workspace.AppendSchemaOverlayEntry(plan.config, t.module, t.entry)
			}
			if err != nil {
				return nil, err
			}
		}
		for _, name := range t.names {
			if t.reason != "" {
				stay(name, t.reason)
				continue
			}
			if _, ok := reasons[name]; !ok {
				reasons[name] = ""
			}
			line := fmt.Sprintf("`%s`: %s", name, t.description())
			if t.hidden {
				plan.hidden = append(plan.hidden, line)
			} else {
				plan.moved = append(plan.moved, line)
			}
		}
	}
	var unread []string
	for _, name := range names {
		reason, ok := reasons[name]
		switch {
		case !ok:
			unread = append(unread, "`"+name+"`")
		case reason != "":
			plan.kept = append(plan.kept, fmt.Sprintf("`%s`: %s", name, reason))
		}
	}
	if len(unread) > 0 {
		plan.kept = append(plan.kept, "no installed module reads "+strings.Join(unread, ", "))
	}
	return plan, nil
}

// parseDotEnv reads contents one line at a time, as the legacy runtime does;
// raw holds each value before unquoting. ok is false when a line does not
// parse: the parse error quotes the line, so it is dropped.
func parseDotEnv(contents []byte) (inputs, raw map[string]string, ok bool) {
	lines := strings.Split(string(contents), "\n")
	inputs = map[string]string{}
	for _, line := range lines {
		vars, err := dotenv.All([]string{line}, func(string) string { return "" }, false)
		if err != nil {
			return nil, nil, false
		}
		maps.Copy(inputs, vars)
	}
	return inputs, dotenv.AllRaw(lines), true
}

// dotEnvModuleTargets lists the arguments of mod, installed as module, that
// the variables names of the root .env set. own names the variables of the
// module's own .env.
func dotEnvModuleTargets(ctx context.Context, mod *core.Module, module dotEnvModule, names []string, inputs, raw map[string]string, own []string) ([]*dotEnvTarget, error) {
	ownDefaults := core.NewEnvFile(false)
	for _, name := range own {
		ownDefaults = ownDefaults.WithVariable(name, "")
	}
	ownTargets, err := mod.UserDefaultTargets(ctx, ownDefaults)
	if err != nil {
		return nil, err
	}
	ownConstructor := slices.ContainsFunc(ownTargets, func(t core.UserDefaultTarget) bool { return t.Function == nil })
	var targets []*dotEnvTarget
	for _, name := range names {
		defaults, err := dotEnvModuleDefaults(ctx, name, module.entry, module.name, mod.OriginalName)
		if err != nil {
			return nil, err
		}
		found, err := mod.UserDefaultTargets(ctx, defaults)
		if err != nil {
			return nil, err
		}
		for _, t := range found {
			i := slices.IndexFunc(targets, func(other *dotEnvTarget) bool { return other.UserDefaultTarget == t })
			if i < 0 {
				targets = append(targets, &dotEnvTarget{
					UserDefaultTarget: t,
					module:            module.name,
					input:             inputs[name],
					shadowed:          t.Function == nil && ownConstructor || slices.Contains(ownTargets, t),
				})
				i = len(targets) - 1
			}
			target := targets[i]
			target.names = append(target.names, name)
			target.conflict = target.conflict || target.input != inputs[name]
			target.expands = target.expands || strings.ContainsAny(raw[name], "$`")
		}
	}
	return targets, nil
}

// dotEnvReport is the migration report section of the .env step. It names
// variables, never their values.
func dotEnvReport(plan *dotEnvPlan) string {
	var b strings.Builder
	b.WriteString("## `.env` defaults\n")
	for _, section := range []struct {
		intro string
		lines []string
	}{
		{"Dagger moved these variables to `dagger.toml`: a constructor argument's default to a module setting, a function argument's to a schema-overlay entry.", plan.moved},
		{"These variables set a constructor argument of a module that has settings in `dagger.json`, so they had no effect. Dagger did not migrate them.", plan.hidden},
		{"ACTION: These variables stay in `.env`. Review each one.", plan.kept},
	} {
		if len(section.lines) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s\n\n", section.intro)
		for _, line := range section.lines {
			b.WriteString("- " + line + "\n")
		}
	}
	return b.String()
}

func (t *dotEnvTarget) description() string {
	if t.Function == nil {
		return fmt.Sprintf("constructor argument `%s` of module `%s`", t.Arg.Name, t.module)
	}
	return fmt.Sprintf("argument `%s` of `%s.%s` in module `%s`", t.Arg.OriginalName, t.Object.OriginalName, t.Function.OriginalName, t.module)
}

// dotEnvModuleDefaults is the variable name of the root .env as the legacy
// runtime gives it to an installed module: with each of prefixes cut, and
// also unprefixed to the main module and to the module whose own .env it is.
func dotEnvModuleDefaults(ctx context.Context, name string, entry workspace.ModuleEntry, prefixes ...string) (*core.EnvFile, error) {
	variable := core.NewEnvFile(false).WithVariable(name, "")
	defaults := core.NewEnvFile(false)
	if entry.Main || entry.Source == "." {
		defaults = defaults.WithEnvFiles(variable)
	}
	for _, prefix := range prefixes {
		namespaced, err := variable.Namespace(ctx, prefix)
		if err != nil {
			return nil, err
		}
		defaults = defaults.WithEnvFiles(namespaced)
	}
	return defaults, nil
}

// convertDotEnvTargets gives each target of one module its config value, or
// the reason it stays in .env. The constructor arguments of a module migrate
// together: once a module has settings, the runtime reads none of its
// constructor arguments from .env.
func convertDotEnvTargets(dag *dagql.Server, mod *core.Module, targets []*dotEnvTarget, hasSettings bool) {
	constructorStays := false
	for _, t := range targets {
		t.reason = t.secretReason()
		t.hidden = t.reason == "" && t.Function == nil && hasSettings
		if t.reason == "" && !t.hidden {
			t.reason = t.convert(dag, mod)
		}
		constructorStays = constructorStays || t.Function == nil && t.reason != ""
	}
	for _, t := range targets {
		if constructorStays && t.Function == nil && t.reason == "" && !t.hidden {
			t.reason = "another constructor argument of the module stays in " + dotEnvFileName
		}
	}
}

func (t *dotEnvTarget) convert(dag *dagql.Server, mod *core.Module) string {
	switch {
	case t.conflict:
		return "other variables set the same argument to another value"
	case t.expands:
		return "its value expands a variable, which dagger.toml cannot do"
	case t.shadowed && t.Function == nil:
		return "the module's own .env sets a constructor argument, which the runtime stops reading once the module has settings"
	case t.shadowed:
		return "the module's own .env sets it too, and would override a schema-overlay default"
	}
	fn := t.Function
	if fn == nil {
		fn = t.Object.Constructor.Value.Self()
	}
	typeDef := t.Arg.TypeDef.Self()
	value, err := mod.UserInputValue(typeDef, t.input)
	if err == nil {
		t.entry, err = mod.OverlayEntryFor(dag, t.Object, fn, t.Arg, value)
	}
	if err != nil {
		return fmt.Sprintf("its value is no valid %s", typeDef.ToType())
	}
	// Checked before any write, as a constructor argument that stays keeps
	// its module's others in .env.
	if _, err := workspace.AppendSchemaOverlayEntry(nil, t.module, t.entry); err != nil {
		return "dagger.toml cannot hold its value"
	}
	if t.elemTypeDef().Kind == core.TypeDefKindObject && isHostPath(t.entry.DefaultValue) {
		return "it is an absolute or home path on the host"
	}
	if s, ok := t.entry.DefaultValue.(string); ok && t.Function == nil && t.elemTypeDef().Kind != core.TypeDefKindObject {
		if name, isEnv := strings.CutPrefix(s, "env://"); isEnv && name != "" {
			return "a setting reads an env:// value from the caller's environment, where .env passed the text"
		}
	}
	return ""
}

// secretReason is why a Secret argument's value stays in .env: plaintext, or a
// reference that reads the host or runs a command on it.
func (t *dotEnvTarget) secretReason() string {
	if !isSecretTypeDef(t.elemTypeDef()) {
		return ""
	}
	if hasSchemelessString(t.input) {
		return "a Secret needs a <provider>:// reference"
	}
	for _, ref := range strings.Split(t.input, ",") {
		scheme, _, _ := strings.Cut(strings.TrimSpace(ref), "://")
		if slices.Contains(hostSecretSchemes, scheme) {
			return fmt.Sprintf("a %s:// Secret reads the host, which a committed dagger.toml should not do", scheme)
		}
	}
	return ""
}

func (t *dotEnvTarget) elemTypeDef() *core.TypeDef {
	typeDef := t.Arg.TypeDef.Self()
	if typeDef.Kind == core.TypeDefKindList && typeDef.AsList.Valid {
		return typeDef.AsList.Value.Self().ElementTypeDef.Self()
	}
	return typeDef
}

func isHostPath(value any) bool {
	values, ok := value.([]any)
	if !ok {
		values = []any{value}
	}
	return slices.ContainsFunc(values, func(v any) bool {
		s, ok := v.(string)
		return ok && (strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~"))
	})
}
