package schema

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
)

type toolchainCustomization struct {
	module string
	cust   *modules.ModuleConfigArgument
}

type toolchainOverlayEntry struct {
	toolchainCustomization
	entry workspace.SchemaOverlayEntry
}

// migrateFunctionCustomizations gives the default of each function
// customization of a migrated dagger.json toolchain a schema-overlay entry.
// The function is found as the legacy runtime finds it, from the toolchain's
// main object, so the toolchain's module is loaded to learn its types.
func (s *workspaceSchema) migrateFunctionCustomizations(ctx context.Context, ws *core.Workspace, stage *workspaceMigrationStage) error {
	data, err := core.DirectoryReadFile(ctx, stage.staged, filepath.ToSlash(stage.configPath))
	if err != nil {
		return err
	}
	cfg, err := workspace.ParseConfig(data)
	if err != nil {
		return fmt.Errorf("migrate %s: %w", stage.configPath, err)
	}
	var custs []toolchainCustomization
	for _, file := range slices.Sorted(maps.Keys(stage.legacyConfigs)) {
		for _, tc := range stage.legacyConfigs[file].Toolchains {
			if tc == nil {
				continue
			}
			if _, ok := cfg.Modules[tc.Name]; !ok {
				continue
			}
			for _, cust := range tc.Customizations {
				if cust != nil && len(cust.Function) > 0 && cust.Default != "" {
					custs = append(custs, toolchainCustomization{module: tc.Name, cust: cust})
				}
			}
		}
	}
	if len(custs) == 0 {
		return nil
	}

	introspectCtx, srv, err := workspaceSettingsHintIntrospectionContext(ctx, ws)
	if err != nil {
		return err
	}
	type loadedModule struct {
		mod *core.Module
		err error
	}
	loaded := map[string]loadedModule{}
	var gaps int
	var report strings.Builder
	addGap := func(c toolchainCustomization, err error) {
		gaps++
		name := strings.Join(append(slices.Clone(c.cust.Function), c.cust.Argument), ".")
		report.WriteString(workspace.MigrationReportEntry(c.module, fmt.Sprintf("function setting %q: %v", name, err), c.cust) + "\n")
	}
	var entries []toolchainOverlayEntry
	for _, c := range custs {
		l, ok := loaded[c.module]
		if !ok {
			l.mod, l.err = introspectWorkspaceModule(introspectCtx, srv, ws, filepath.Dir(stage.configPath), cfg.Modules[c.module].Source)
			loaded[c.module] = l
		}
		var entry workspace.SchemaOverlayEntry
		err := l.err
		if err == nil {
			entry, err = l.mod.LegacyCustomizationOverlay(srv, c.cust)
		}
		if err != nil {
			addGap(c, err)
			continue
		}
		// A .env default, migrated first, overrides a customization's.
		if slices.ContainsFunc(cfg.Modules[c.module].SchemaOverlay, entry.SameTarget) {
			continue
		}
		// The legacy runtime applies customizations in order, so the last one
		// for an argument wins.
		if i := slices.IndexFunc(entries, func(e toolchainOverlayEntry) bool {
			return e.module == c.module && e.entry.SameTarget(entry)
		}); i >= 0 {
			entries[i] = toolchainOverlayEntry{c, entry}
		} else {
			entries = append(entries, toolchainOverlayEntry{c, entry})
		}
	}
	for _, e := range entries {
		updated, err := workspace.AppendSchemaOverlayEntry(data, e.module, e.entry)
		if err != nil {
			addGap(e.toolchainCustomization, err)
			continue
		}
		data = updated
	}

	step := &core.WorkspaceMigrationStep{
		Code:        "legacy-function-customizations",
		Description: "Moved function customizations to schema-overlay entries",
	}
	if gaps > 0 {
		step.Warnings = []string{fmt.Sprintf("%d function customization(s) need review; see %s", gaps, workspaceMigrationReportPath)}
	}
	return stage.commitLegacyDefaults(ctx, data, report.String(), "migrate function customizations", step)
}

// commitLegacyDefaults stages config, the updated workspace config, with
// report appended to the migration report and the files remove removed, as
// step.
func (stage *workspaceMigrationStage) commitLegacyDefaults(ctx context.Context, config []byte, report, spanName string, step *core.WorkspaceMigrationStep, remove ...string) error {
	after, err := withWorkspaceMigrationFile(ctx, stage.staged, stage.configPath, config, spanName)
	if err != nil {
		return err
	}
	for _, file := range remove {
		if after, err = removeWorkspaceMigrationFile(ctx, after, file, "remove "+file, "migration remove "+file); err != nil {
			return err
		}
	}
	if report != "" {
		reportPath := filepath.Join(filepath.Dir(stage.configPath), workspaceMigrationReportPath)
		var existing []byte
		exists, err := workspaceMigrationPathExists(ctx, after, reportPath)
		if err == nil && exists {
			existing, err = core.DirectoryReadFile(ctx, after, filepath.ToSlash(reportPath))
		}
		if err != nil {
			return err
		}
		updated := workspaceMigrationAppendReportEntry(existing, report)
		if after, err = withWorkspaceMigrationFile(ctx, after, reportPath, updated, "migration report: "+workspaceMigrationDisplayPath(reportPath)); err != nil {
			return err
		}
	}
	if step.Changes, err = workspaceMigrationChanges(ctx, after, stage.staged); err != nil {
		return err
	}
	stage.staged = after
	stage.legacy.Steps = append(stage.legacy.Steps, step)
	return nil
}
