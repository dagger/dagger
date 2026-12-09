package daggercmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/charmbracelet/x/ansi"
	workspacepkg "github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/engine/client"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// workspaceSettingFields lists the setting fields to request, richest first.
// Older engines lack the later additions (isString, defaultValue, isList,
// isObject), so loading falls back through this list on "Cannot query field"
// errors.
var workspaceSettingFields = []string{
	"key value description defaultValue isString isList isObject",
	"key value description defaultValue isList isObject",
	"key value description isList isObject",
	"key value description",
}

func workspaceSettingsQuery(selection string) string {
	return `
query WorkspaceSettings {
  currentWorkspace {
    modules {
      name
      ` + selection + `
    }
  }
}
`
}

func workspaceModuleSettingsQuery(selection string) string {
	return `
query WorkspaceModuleSettings($module: String!) {
  currentWorkspace {
    module(name: $module) {
      name
      ` + selection + `
    }
  }
}
`
}

const workspaceMainQuery = `
query WorkspaceMain {
  currentWorkspace {
    modules {
      name
      main
    }
  }
}
`

const workspaceModuleFunctionsQuery = `
query WorkspaceModuleFunctions($module: String!) {
  currentWorkspace {
    module(name: $module) {
      functions
    }
  }
}
`

var settingsCmd = newSettingsCmd(false)
var settingsAliasCmd = newSettingsCmd(false)

func init() {
	addWorkspaceHereFlag(settingsCmd)
	addWorkspaceHereFlag(settingsAliasCmd)
}

var (
	workspaceSettingsUnset  bool
	workspaceSettingsGlobal bool
	workspaceSettingsWide   bool
)

func newSettingsCmd(hidden bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "settings [module] [key] [value...]",
		Short:  "Get, set, or unset module settings (use --env for an env overlay)",
		Hidden: hidden,
		Args:   cobra.ArbitraryArgs,
		RunE:   runWorkspaceSettings,
	}
	cmd.Flags().BoolVarP(&workspaceSettingsUnset, "unset", "u", false, "Remove the setting from workspace config")
	cmd.Flags().BoolVarP(&workspaceSettingsGlobal, "global", "g", false, "Store the setting in user-level config instead of the repository, keyed by the workspace's git remote")
	cmd.Flags().BoolVar(&workspaceSettingsWide, "wide", false, "List settings with full values and descriptions, wrapped to the terminal width instead of truncated")
	return cmd
}

func runWorkspaceSettings(cmd *cobra.Command, args []string) error {
	if workspaceSettingsUnset && len(args) != 2 {
		return fmt.Errorf("--unset requires MODULE and KEY arguments")
	}
	if workspaceSettingsGlobal && !workspaceSettingsUnset && len(args) < 3 {
		return fmt.Errorf("--global stores a setting in user-level config; pass MODULE KEY VALUE to set or use --unset (reads always show the effective value)")
	}
	if workspaceSettingsWide && len(args) > 1 {
		return fmt.Errorf("--wide applies to listing settings; pass at most a MODULE argument")
	}
	envWrite := len(args) >= 3 && !workspaceSettingsUnset && workspaceEnv != ""
	err := runWorkspaceSettingsSession(cmd, args, envWrite, false)
	if envWrite && isUndefinedEnvError(err, workspaceEnv) {
		// A write is the gesture that creates a missing env. The first attempt
		// applies the overlay so existing envs keep full discovery (including
		// modules the env itself adds); only when the env turns out not to
		// exist retry without it, addressing the env explicitly in the config
		// key instead.
		return runWorkspaceSettingsSession(cmd, args, envWrite, true)
	}
	return err
}

// isUndefinedEnvError reports whether err is the engine rejecting the named
// env as undefined. The engine marks the error with GraphQL extensions
// (workspace.UndefinedEnvError), so match those structurally when present;
// fall back to the message prefix for errors that cross boundaries without
// extensions (version-skewed engines, session-connect failures).
func isUndefinedEnvError(err error, env string) bool {
	if err == nil {
		return false
	}
	var gqlErr *gqlerror.Error
	if errors.As(err, &gqlErr) && gqlErr.Extensions["_type"] == workspacepkg.UndefinedEnvErrorType {
		name, _ := gqlErr.Extensions["env"].(string)
		return name == env
	}
	return strings.Contains(err.Error(), fmt.Sprintf(workspacepkg.UndefinedEnvErrorPrefix, env))
}

func runWorkspaceSettingsSession(cmd *cobra.Command, args []string, envWrite, suppressEnv bool) error {
	params := client.Params{}
	if suppressEnv {
		noEnv := ""
		params.WorkspaceEnv = &noEnv
	}
	return withEngine(cmd.Context(), params, func(ctx context.Context, engineClient *client.Client) error {
		moduleName := ""
		if len(args) > 0 {
			moduleName = args[0]
		}

		state, err := loadWorkspaceSettingsState(ctx, engineClient.Dagger(), moduleName)
		if err != nil {
			return err
		}

		if workspaceSettingsUnset {
			setting, err := state.lookupSetting(args[1])
			if err != nil {
				return err
			}
			if workspaceSettingsGlobal {
				return unsetUserConfigValue(ctx, userScopedConfigKey(workspaceSettingConfigKey(setting.Module, setting.Key)))
			}
			return state.Workspace.
				WithoutConfigValue(workspaceSettingConfigKey(setting.Module, setting.Key), core.WorkspaceWithoutConfigValueOpts{Here: workspaceHere}).
				Export(ctx)
		}

		switch len(args) {
		case 0, 1:
			listed := slices.Clone(state.Settings)
			for _, setting := range state.FunctionSettings {
				if moduleName != "" || setting.Value != "" {
					listed = append(listed, setting)
				}
				// All modules' function arguments are too many to list: a line
				// points at each module's.
				if moduleName == "" && !slices.ContainsFunc(listed, func(s workspaceSetting) bool { return s.hint != "" && s.Module == setting.Module }) {
					listed = append(listed, workspaceSetting{Module: setting.Module, hint: "Run `dagger module settings " + setting.Module + "` to see all the settings for the module"})
				}
			}
			// Each module's constructor, then its main object's functions, then
			// other objects', then its hint.
			rank := func(s workspaceSetting) int {
				if s.hint != "" {
					return 3
				}
				return strings.Count(s.Key, ".")
			}
			slices.SortStableFunc(listed, func(a, b workspaceSetting) int {
				return cmp.Or(cmp.Compare(a.Module, b.Module), cmp.Compare(rank(a), rank(b)))
			})
			return writeWorkspaceSettingsTable(cmd.OutOrStdout(), listed, workspaceSettingsWide)
		case 2:
			setting, err := state.lookupSetting(args[1])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), workspaceSettingDisplayValue(setting))
			return err
		default:
			setting, err := state.lookupSetting(args[1])
			if err != nil {
				return err
			}
			value, values, err := workspaceSettingWriteValue(setting, args[2:])
			if err != nil {
				return err
			}
			if values == nil {
				value, err = normalizeMainFunctionRef(ctx, engineClient.Dagger(), setting, value)
				if err != nil {
					return err
				}
			}
			if workspaceSettingsGlobal {
				// User-level writes happen client-side; --env composes there
				// through userScopedConfigKey, and a personal env comes into
				// being by the write itself, so none of the env staging below
				// applies.
				return writeUserConfigValue(ctx, userScopedConfigKey(workspaceSettingConfigKey(setting.Module, setting.Key)), value, values, setting.storesString())
			}
			key := workspaceSettingConfigKey(setting.Module, setting.Key)
			target := state.Workspace
			creates := false
			if envWrite {
				key = workspaceEnvSettingConfigKey(workspaceEnv, setting.Module, setting.Key)
				// Always check, even when the first phase loaded with the env
				// applied: the env may exist only in the user-level overlay,
				// in which case this write still creates the repo-side env
				// section and should say so.
				creates, target, err = workspaceEnvWriteCreates(ctx, state.Workspace, workspaceEnv, workspaceHere)
				if err != nil {
					return err
				}
			}
			if err := target.
				WithConfigValue(key, value, core.WorkspaceWithConfigValueOpts{Values: values, Here: workspaceHere}).
				Export(ctx); err != nil {
				return err
			}
			if creates {
				fmt.Fprintf(cmd.OutOrStdout(), "Created env %q\n", workspaceEnv)
			}
			return nil
		}
	})
}

type workspaceSetting struct {
	Module       string
	Key          string
	Value        string
	Description  string
	DefaultValue string
	IsString     bool
	IsList       bool
	IsObject     bool

	hint string
}

// storesString reports whether the setting's value is stored as a config
// string whatever it looks like: a string, or the address of an object.
// Engines that predate isString report every string setting as untyped, and
// there the value is typed by what it looks like.
func (s workspaceSetting) storesString() bool {
	return s.IsString || s.IsObject
}

// workspaceSettingDisplayValue renders a setting for output: the configured
// value when set, otherwise the constructor default marked as such so a
// default is never mistaken for a value the user wrote.
func workspaceSettingDisplayValue(setting workspaceSetting) string {
	if setting.Value != "" || setting.DefaultValue == "" {
		return setting.Value
	}
	return setting.DefaultValue + " (default)"
}

// normalizeMainFunctionRef rewrites a short-form main function
// reference ("image") to the DAG address the config stores
// ("dag://provider/image"). Only object-typed settings are candidates, so a
// string setting whose value matches a function name is left alone.
func normalizeMainFunctionRef(ctx context.Context, dag *dagger.Client, setting workspaceSetting, value string) (string, error) {
	if !setting.IsObject || !workspacepkg.IsShortFormModuleRef(value) {
		return value, nil
	}

	var modules struct {
		CurrentWorkspace struct {
			Modules []struct {
				Name string
				Main bool
			}
		}
	}
	if err := dag.Do(ctx, &dagger.Request{Query: workspaceMainQuery}, &dagger.Response{Data: &modules}); err != nil {
		return "", err
	}
	main := ""
	for _, module := range modules.CurrentWorkspace.Modules {
		if module.Main {
			main = module.Name
			break
		}
	}
	if main == "" {
		return value, nil
	}

	var functions struct {
		CurrentWorkspace struct {
			Module struct {
				Functions []string
			}
		}
	}
	if err := dag.Do(ctx, &dagger.Request{
		Query:     workspaceModuleFunctionsQuery,
		Variables: map[string]any{"module": main},
	}, &dagger.Response{Data: &functions}); err != nil {
		return "", err
	}
	if containsFieldName(functions.CurrentWorkspace.Module.Functions, value) {
		return "dag://" + main + "/" + value, nil
	}
	return value, nil
}

// isUnknownGraphQLFieldError reports whether the engine predates a requested field.
func isUnknownGraphQLFieldError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Cannot query field")
}

// workspaceSettingWriteValue maps trailing CLI args onto WithConfigValue's
// value/values split. A scalar setting takes a single value, passed through
// unchanged so auto-detection keeps its behavior. A list setting always
// writes an explicit list so the config stores a TOML array: multiple values
// are its elements verbatim, and a single value is parsed into elements
// (comma-separated, optionally bracketed or quoted) so "." stores as ["."]
// rather than ".". An empty list is written as the "[]" value, which the
// engine converts, because the SDK omits an empty values list. Engines that
// predate isList report every setting as scalar, and there the single-value
// form falls back to the string write.
func workspaceSettingWriteValue(setting workspaceSetting, args []string) (string, []string, error) {
	if !setting.IsList {
		if len(args) == 1 {
			return args[0], nil, nil
		}
		return "", nil, fmt.Errorf("setting %q of module %q is not a list and accepts a single value", setting.Key, setting.Module)
	}
	if len(args) > 1 {
		return "", args, nil
	}
	values, err := workspacepkg.ParseListValue(args[0])
	if err != nil {
		return "", nil, fmt.Errorf("setting %q of module %q is a list: %w", setting.Key, setting.Module, err)
	}
	if len(values) == 0 {
		return "[]", values, nil
	}
	return "", values, nil
}

type workspaceSettingsState struct {
	Workspace        *core.Workspace
	Module           string
	Settings         []workspaceSetting
	FunctionSettings []workspaceSetting
}

type workspaceSettingsModule struct {
	Name             string
	Settings         []workspaceSetting
	FunctionSettings []workspaceSetting `json:"__functionSettings"`
}

func queryWorkspaceSettingsModules(ctx context.Context, dag *dagger.Client, moduleName, selection string) ([]workspaceSettingsModule, error) {
	if moduleName == "" {
		var res struct {
			CurrentWorkspace struct {
				Modules []workspaceSettingsModule
			}
		}
		err := dag.Do(ctx, &dagger.Request{Query: workspaceSettingsQuery(selection)}, &dagger.Response{Data: &res})
		return res.CurrentWorkspace.Modules, err
	}
	var res struct {
		CurrentWorkspace struct {
			Module workspaceSettingsModule
		}
	}
	err := dag.Do(ctx, &dagger.Request{
		Query:     workspaceModuleSettingsQuery(selection),
		Variables: map[string]any{"module": moduleName},
	}, &dagger.Response{Data: &res})
	return []workspaceSettingsModule{res.CurrentWorkspace.Module}, err
}

func loadWorkspaceSettingsState(ctx context.Context, dag *dagger.Client, moduleName string) (*workspaceSettingsState, error) {
	var modules []workspaceSettingsModule
	var err error
	for _, fields := range workspaceSettingFields {
		modules, err = queryWorkspaceSettingsModules(ctx, dag, moduleName, "settings { "+fields+" }")
		if !isUnknownGraphQLFieldError(err) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	// Engines that predate function settings have no __functionSettings.
	functionModules, err := queryWorkspaceSettingsModules(ctx, dag, moduleName, "__functionSettings { "+workspaceSettingFields[0]+" }")
	if err != nil && !isUnknownGraphQLFieldError(err) {
		return nil, err
	}

	state := &workspaceSettingsState{
		Workspace: core.NewQuery(dag).CurrentWorkspace(),
		Module:    moduleName,
		Settings:  make([]workspaceSetting, 0),
	}
	for _, module := range append(modules, functionModules...) {
		for _, setting := range module.Settings {
			setting.Module = module.Name
			state.Settings = append(state.Settings, setting)
		}
		for _, setting := range module.FunctionSettings {
			setting.Module = module.Name
			state.FunctionSettings = append(state.FunctionSettings, setting)
		}
	}
	return state, nil
}

func (s *workspaceSettingsState) lookupSetting(name string) (workspaceSetting, error) {
	if len(s.Settings)+len(s.FunctionSettings) == 0 {
		return workspaceSetting{}, fmt.Errorf("module %q has no discoverable settings", s.Module)
	}
	for _, setting := range slices.Concat(s.Settings, s.FunctionSettings) {
		keyParts, nameParts := strings.Split(setting.Key, "."), strings.Split(name, ".")
		if len(keyParts) != len(nameParts) {
			continue
		}
		matches := true
		for i, part := range keyParts {
			matches = matches && (strings.EqualFold(part, nameParts[i]) || strings.EqualFold(cliName(part), nameParts[i]))
		}
		if matches {
			return setting, nil
		}
	}
	return workspaceSetting{}, fmt.Errorf("module %q has no setting %q", s.Module, name)
}

func workspaceSettingConfigKey(moduleName, settingName string) string {
	return workspacepkg.JoinConfigPath(workspacepkg.SettingConfigPath(moduleName, settingName)...)
}

// workspaceEnvSettingConfigKey addresses a setting in an env overlay through
// raw env.<name>.* storage, which withConfigValue writes without requiring the
// env to pre-exist (the write creates it).
func workspaceEnvSettingConfigKey(envName, moduleName, settingName string) string {
	return workspacepkg.JoinConfigPath(append([]string{"env", envName}, workspacepkg.SettingConfigPath(moduleName, settingName)...)...)
}

// writeWorkspaceSettingsTable lists settings as a table fitted to the terminal
// width. Cells that don't fit are truncated, or, when wide, wrapped within
// their column so values and descriptions are shown whole.
func writeWorkspaceSettingsTable(out io.Writer, settings []workspaceSetting, wide bool) error {
	return writeWorkspaceSettingsTableAtWidth(out, settings, getViewWidth(), wide, stdoutIsTTY && !termenv.EnvNoColor())
}

const (
	workspaceSettingsColumnPadding = 2
	workspaceSettingsModuleMax     = 20
	workspaceSettingsKeyMax        = 24
	workspaceSettingsValueMax      = 32
	workspaceSettingsValueReserve  = 18
	workspaceSettingsDescReserve   = 24
)

var workspaceSettingsHeaders = []string{"MODULE", "OBJECT", "FUNCTION", "KEY", "VALUE", "DESCRIPTION"}

// workspaceSettingsIdentityColumns counts the columns that name a setting,
// before VALUE and DESCRIPTION.
const workspaceSettingsIdentityColumns = 4

// writeWorkspaceSettingsTableAtWidth fits the table to viewWidth. With faint,
// the rows of settings that are not set are faint, so set ones stand out. A
// setting with a hint is a line that is never cut: it starts at DESCRIPTION,
// or at OBJECT when it would not fit there.
func writeWorkspaceSettingsTableAtWidth(out io.Writer, settings []workspaceSetting, viewWidth int, wrap, faint bool) error {
	if len(settings) == 0 {
		_, err := fmt.Fprintln(out, "(no settings)")
		return err
	}

	rows := make([][]string, 0, len(settings)+1)
	rows = append(rows, workspaceSettingsHeaders)
	quiet := []bool{false}
	hints := []string{""}
	for i, setting := range settings {
		module := setting.Module
		if setting.hint != "" && i > 0 && settings[i-1].Module == module {
			module = ""
		}
		quiet = append(quiet, faint && setting.hint == "" && setting.Value == "")
		hints = append(hints, setting.hint)
		// The marker leads, so that a cut cell still tells a default from a value.
		value := setting.Value
		if value == "" && setting.DefaultValue != "" {
			value = "(default) " + setting.DefaultValue
		}
		description := workspaceSettingShortDescription(setting.Description)
		if wrap {
			description = strings.Join(strings.Fields(setting.Description), " ")
		}
		// A key names its object, function and argument (see workspacepkg.SettingConfigPath).
		parts := strings.Split(setting.Key, ".")
		var object, function string
		if len(parts) == 3 {
			object = parts[0]
		}
		if len(parts) > 1 {
			function = parts[len(parts)-2]
		}
		rows = append(rows, []string{
			workspaceSettingSingleLine(module),
			object,
			function,
			parts[len(parts)-1],
			workspaceSettingSingleLine(value),
			workspaceSettingSingleLine(description),
		})
	}

	var widths []int
	if wrap {
		widths = workspaceSettingsWrappedColumnWidths(rows, viewWidth)
	} else {
		widths = workspaceSettingsColumnWidths(rows, viewWidth)
	}
	for r, row := range rows {
		if hints[r] != "" {
			start := (len(widths) - 1) * workspaceSettingsColumnPadding
			for _, width := range widths[:len(widths)-1] {
				start += width
			}
			if start+ansi.StringWidth(hints[r]) > viewWidth {
				start = widths[0] + workspaceSettingsColumnPadding
			}
			module := ansi.Truncate(row[0], widths[0], "…")
			if _, err := fmt.Fprintln(out, module+strings.Repeat(" ", start-ansi.StringWidth(module))+hints[r]); err != nil {
				return err
			}
			continue
		}
		cells := make([][]string, len(row))
		height := 1
		for column, cell := range row {
			if wrap {
				cells[column] = strings.Split(ansi.Wrap(cell, widths[column], ""), "\n")
			} else {
				cells[column] = []string{ansi.Truncate(cell, widths[column], "…")}
			}
			height = max(height, len(cells[column]))
		}
		for i := range height {
			var line strings.Builder
			for column := range row {
				var cell string
				if i < len(cells[column]) {
					cell = strings.TrimRight(cells[column][i], " ")
				}
				if quiet[r] && column > 0 && cell != "" {
					cell = termenv.String(cell).Faint().String()
				}
				line.WriteString(cell)
				if column < len(row)-1 {
					padding := widths[column] - ansi.StringWidth(cell) + workspaceSettingsColumnPadding
					line.WriteString(strings.Repeat(" ", padding))
				}
			}
			if _, err := fmt.Fprintln(out, strings.TrimRight(line.String(), " ")); err != nil {
				return err
			}
		}
	}
	return nil
}

// workspaceSettingsWrappedColumnWidths fits every column to the view, for
// cells that wrap within their column. Only a view narrower than the headers
// themselves overflows.
func workspaceSettingsWrappedColumnWidths(rows [][]string, viewWidth int) []int {
	full := workspaceSettingsFullColumnWidths(rows)
	minimums := make([]int, len(workspaceSettingsHeaders))
	for column, header := range workspaceSettingsHeaders {
		minimums[column] = ansi.StringWidth(header)
	}
	contentWidth := viewWidth - workspaceSettingsColumnPadding*(len(workspaceSettingsHeaders)-1)
	return workspaceSettingsFitWidths(full, minimums, contentWidth)
}

// workspaceSettingsFullColumnWidths sizes every column to its widest cell.
func workspaceSettingsFullColumnWidths(rows [][]string) []int {
	widths := make([]int, len(workspaceSettingsHeaders))
	for _, row := range rows {
		for column, cell := range row {
			widths[column] = max(widths[column], ansi.StringWidth(cell))
		}
	}
	return widths
}

func workspaceSettingsColumnWidths(rows [][]string, viewWidth int) []int {
	minimums := make([]int, len(workspaceSettingsHeaders))
	desired := make([]int, len(workspaceSettingsHeaders))
	for column, header := range workspaceSettingsHeaders {
		minimums[column] = ansi.StringWidth(header)
		desired[column] = minimums[column]
	}
	for _, row := range rows[1:] {
		for column, cell := range row {
			desired[column] = max(desired[column], ansi.StringWidth(cell))
		}
	}
	desired = workspaceSettingsCapIdentityWidths(desired)
	desired[workspaceSettingsIdentityColumns] = min(desired[workspaceSettingsIdentityColumns], workspaceSettingsValueMax)
	contentWidth := viewWidth - workspaceSettingsColumnPadding*(len(workspaceSettingsHeaders)-1)
	return workspaceSettingsFitWidths(desired, minimums, contentWidth)
}

// workspaceSettingsFitWidths grows the columns from their minimums toward
// their desired widths until they fill contentWidth, in turn: the columns that
// name a setting together with VALUE up to its reserve, then DESCRIPTION up to
// its reserve, then every column whole. A reader needs a setting's name and
// value; its description only explains them.
func workspaceSettingsFitWidths(desired, minimums []int, contentWidth int) []int {
	value, description := workspaceSettingsIdentityColumns, workspaceSettingsIdentityColumns+1
	goal := workspaceSettingsCapIdentityWidths(desired)
	goal[value] = min(desired[value], max(minimums[value], workspaceSettingsValueReserve))
	goal[description] = minimums[description]
	widths := workspaceSettingsFitColumns(goal, minimums, contentWidth)
	goal[description] = min(desired[description], max(minimums[description], workspaceSettingsDescReserve))
	widths = workspaceSettingsFitColumns(goal, widths, contentWidth)
	return workspaceSettingsFitColumns(desired, widths, contentWidth)
}

func workspaceSettingsCapIdentityWidths(widths []int) []int {
	capped := slices.Clone(widths)
	for column := range workspaceSettingsIdentityColumns - 1 {
		capped[column] = min(capped[column], workspaceSettingsModuleMax)
	}
	capped[workspaceSettingsIdentityColumns-1] = min(capped[workspaceSettingsIdentityColumns-1], workspaceSettingsKeyMax)
	return capped
}

// workspaceSettingsFitColumns grows columns from their minimums toward their
// desired widths, one unit each in turn, until they fill available.
func workspaceSettingsFitColumns(desired, minimums []int, available int) []int {
	widths := slices.Clone(minimums)
	extra := available
	for _, width := range minimums {
		extra -= width
	}
	for grew := true; grew && extra > 0; {
		grew = false
		for column := range widths {
			if extra > 0 && widths[column] < desired[column] {
				widths[column]++
				extra--
				grew = true
			}
		}
	}
	return widths
}

func workspaceSettingSingleLine(value string) string {
	replacer := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ")
	return replacer.Replace(value)
}

func workspaceSettingShortDescription(description string) string {
	return strings.SplitN(description, "\n", 2)[0]
}
