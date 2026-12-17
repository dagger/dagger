package dangv2

import (
	"context"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/vito/dang/v2/pkg/dang"

	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/engine"
)

// ConfigFilename is the Dang project file that declares the versions a Dang
// module is written against.
const ConfigFilename = "dang.toml"

// DefaultEntrypointEngineVersion is the engine version of a Dang module
// entrypoint whose dang.toml declares no Dagger version, or that has no
// dang.toml at all.
//
// Entrypoints written before the version could be declared were served at
// whatever engine ran them, v1.0.0-beta.16 to v1.0.0-beta.25: the v1 API,
// Dang 2.1 and the naming rules from before the cut at
// engine.IdentifierCasingVersion (v1.0.0-beta.26). This is the last of those
// releases, so an entrypoint keeps the API they shipped, including what the
// releases from engine.PrereleaseViewsVersion on added (they have views of
// their own), without the renames. It is pinned and must NOT follow
// engine.Version: an entrypoint that declares nothing would otherwise change
// meaning with every engine release.
const DefaultEntrypointEngineVersion = "v1.0.0-beta.25"

// DefaultEntrypointDangVersion is the Dang version of a Dang module entrypoint
// whose dang.toml declares no Dang version, or that has no dang.toml at all:
// Dang 2.1, as engines before Dang 2.4 evaluated them. It is pinned and must
// NOT follow dang.CurrentVersion, for the same reason as
// DefaultEntrypointEngineVersion.
var DefaultEntrypointDangVersion = dang.Version2_1

// Dang25ModuleVersion is the first engine version whose Dang SDK modules
// default to Dang 2.5 (dang.Version2_5): the first Dang version this engine
// embeds after 2.1, which requires `!` on type patterns (from Dang 2.4) and
// interpolates `${...}` in strings (from Dang 2.5). No released engine
// defaulted to Dang 2.4. Modules written for an earlier engine keep Dang 2.1,
// which that engine evaluated them as. Until a release ships Dang 2.5, if the
// release it names ships without it, move it to a later one.
const Dang25ModuleVersion = "v1.0.0-beta.28"

// Versions are the versions a Dang module is written against.
type Versions struct {
	// Engine is the Dagger engine version: the module's engineVersion, which
	// selects its API view, naming rules and default caching.
	Engine string
	// Dang is the Dang language version the module source is parsed as.
	Dang dang.Version
	// DeclaredEngine is the Dagger version the dang.toml declares, if any.
	// Engine is that version unless an API-chain override was supplied.
	DeclaredEngine string
	// DangDeclared reports whether the dang.toml declares Dang.
	DangDeclared bool
}

// DangString is the Dang version as dang.toml writes it, e.g. "2.1".
func (v Versions) DangString() string {
	return v.Dang.String()
}

// DefaultEntrypointVersions are the versions of an entrypoint that no
// dang.toml governs.
func DefaultEntrypointVersions() Versions {
	return Versions{
		Engine: DefaultEntrypointEngineVersion,
		Dang:   DefaultEntrypointDangVersion,
	}
}

// ResolveEntrypointVersions reads the versions of a Dang module entrypoint
// from the dang.toml that governs it, data, at configPath (used in errors).
// Nil data means no dang.toml governs the entrypoint.
//
// A Dagger import's `dagger = "vX.Y.Z"` is the engine version. Without one
// (no dang.toml, no Dagger import, or `dagger = true`), the engine version is
// DefaultEntrypointEngineVersion. `dang = "X.Y"` is the Dang version. Without
// one (or without a dang.toml), the Dang version is
// DefaultEntrypointDangVersion, whatever the engine version, so that it does
// not follow dang.CurrentVersion forward.
//
// A declared engine version must be one this engine can serve, checked as a
// dagger.json engineVersion is: not older than engine.MinimumModuleVersion,
// and no later base version than engine.Version's. A later prerelease of the
// engine's base version, or the release itself, is accepted and served the
// engine's own view (engine.ModuleAPIViewVersion caps it).
func ResolveEntrypointVersions(ctx context.Context, configPath string, data []byte) (Versions, error) {
	defaults := DefaultEntrypointVersions()
	return resolveVersions(ctx, configPath, data, defaults.Engine, "", func(string) dang.Version {
		return defaults.Dang
	})
}

// DefaultModuleDangVersion is the Dang version of a Dang SDK module (one that
// is not a manifest v2 entrypoint) at engine version engineVersion when no
// dang.toml declares one.
//
// It is the Dang version the engines of that version evaluated such a module
// as, and it is pinned: a module that declares no Dang version keeps meaning
// what it meant, whatever Dang version a later engine embeds.
//
//   - Before engine.MinimumDangV2ModuleVersion: Dang 1.0 (dang.Version1_0),
//     the language of the Dang v1 line.
//   - Before Dang25ModuleVersion: Dang 2.1 (dang.Version2_1).
//   - From Dang25ModuleVersion on: Dang 2.5 (dang.Version2_5).
//
// A new Dang language version that changes the meaning of existing source
// adds a cut here, at the first engine version that embeds it.
func DefaultModuleDangVersion(engineVersion string) dang.Version {
	engineVersion = engine.NormalizeVersion(engineVersion)
	switch {
	case !engine.CheckVersionCompatibility(engine.BaseVersion(engineVersion), engine.MinimumDangV2ModuleVersion):
		return dang.Version1_0
	case !engine.APIVersionAtLeast(engineVersion, Dang25ModuleVersion):
		return dang.Version2_1
	default:
		return dang.Version2_5
	}
}

// DefaultModuleVersions are the versions of a Dang SDK module at engine
// version engineVersion that no dang.toml governs.
func DefaultModuleVersions(engineVersion string) Versions {
	versions, _ := resolveVersions(context.Background(), "", nil, engineVersion, "", DefaultModuleDangVersion) // no dang.toml: no error
	return versions
}

// ResolveModuleVersions reads the versions of a Dang SDK module from the
// dang.toml that governs its source, data, at configPath (used in errors). Nil
// data means no dang.toml governs it. engineVersion is the module's
// engineVersion as its manifest declares it (dagger.json or
// dagger-module.toml).
//
// The dang.toml wins: a Dagger import's `dagger = "vX.Y.Z"` is the engine
// version, whatever the manifest says. Without one (no dang.toml, no Dagger
// import, or `dagger = true`) the engine version is the manifest's, as the
// Dang CLI reads `dagger = true`. `dang = "X.Y"` is the Dang version; without
// one, it is DefaultModuleDangVersion of the resulting engine version.
//
// A declared engine version must be one this engine can serve, as an
// engineVersion must.
func ResolveModuleVersions(ctx context.Context, configPath string, data []byte, engineVersion string) (Versions, error) {
	return ResolveModuleVersionsWithOverride(ctx, configPath, data, engineVersion, "")
}

// ResolveModuleVersionsWithOverride resolves the same declarations, then applies
// an explicit API-chain engine version before choosing an undeclared grammar's
// default. The override is not compatibility-checked here: withEngineVersion can
// also be used to write a requirement for a newer engine without loading code.
func ResolveModuleVersionsWithOverride(ctx context.Context, configPath string, data []byte, engineVersion, override string) (Versions, error) {
	return resolveVersions(ctx, configPath, data, engineVersion, override, DefaultModuleDangVersion)
}

// resolveVersions resolves the versions in data (nil: no dang.toml) with
// defaultEngine as the engine version when none is declared, and
// defaultDang(engine version) as the Dang version when none is declared.
func resolveVersions(
	ctx context.Context,
	configPath string,
	data []byte,
	defaultEngine string,
	override string,
	defaultDang func(engineVersion string) dang.Version,
) (Versions, error) {
	versions := Versions{Engine: engine.NormalizeVersion(defaultEngine)}
	if data == nil {
		if override != "" {
			versions.Engine = override
		}
		versions.Dang = defaultDang(versions.Engine)
		return versions, nil
	}

	// A `dang` version too new for this engine's Dang means the module needs
	// a newer Dagger, not a newer Dang: Dang is built into the engine.
	var raw struct {
		Dang any `toml:"dang"`
	}
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return versions, fmt.Errorf("parse %s: %w", configPath, err)
	}
	if s, ok := raw.Dang.(string); ok {
		if v, tooNew := dangVersionTooNew(s); tooNew {
			return versions, fmt.Errorf("%s: module requires Dang %s, but this Dagger engine supports Dang %s at most; upgrade Dagger", configPath, v, dang.CurrentVersion)
		}
	}

	// Decode into Dang's own types, so the keys parse and validate exactly
	// as Dang reads them.
	var cfg dang.ProjectConfig
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return versions, fmt.Errorf("parse %s: %w", configPath, err)
	}

	var declaredBy string
	for _, name := range slices.Sorted(maps.Keys(cfg.Imports)) {
		source := cfg.Imports[name]
		if source == nil || !source.Dagger.Enabled {
			continue
		}
		version := source.Dagger.VersionString()
		if version == "" {
			// `dagger = true`: no version declared.
			continue
		}
		if declaredBy != "" && version != versions.DeclaredEngine {
			return versions, fmt.Errorf("%s: imports %q and %q declare different Dagger versions, %s and %s",
				configPath, declaredBy, name, versions.DeclaredEngine, version)
		}
		declaredBy = name
		versions.DeclaredEngine = version
	}
	if versions.DeclaredEngine != "" {
		versions.DeclaredEngine = engine.NormalizeVersion(versions.DeclaredEngine)
		versions.Engine = versions.DeclaredEngine

		// The same checks as a dagger.json engineVersion gets (see
		// modules.ParseModuleConfig and loadModuleSourceConfig), so a
		// declared version means the same thing in either place.
		if !engine.CheckVersionCompatibility(versions.Engine, engine.MinimumModuleVersion) {
			return versions, fmt.Errorf("%s: module requires dagger %s, but support for that version has been removed", configPath, versions.Engine)
		}
		if !engine.CheckMaxVersionCompatibility(versions.Engine, engine.BaseVersion(engine.Version)) {
			return versions, fmt.Errorf("%s: module requires dagger %s, but you have %s", configPath, versions.Engine, engine.Version)
		}
	}

	if override != "" {
		versions.Engine = override
	}
	ctx = dang.ContextWithVersion(ctx, defaultDang(versions.Engine))
	versions.Dang = dang.VersionForConfig(ctx, &cfg)
	versions.DangDeclared = !cfg.Dang.IsZero()
	return versions, nil
}

// NativeModuleDependencies reads a native module's dang.toml, data, at
// configPath (used in errors): its dependencies (see ModuleDependencies), and
// the Dagger version it must declare since the manifest declares none.
func NativeModuleDependencies(configPath string, data []byte) ([]*modules.ModuleConfigDependency, string, error) {
	versions, err := ResolveModuleVersions(context.Background(), configPath, data, "")
	if err != nil {
		return nil, "", err
	}
	if versions.DeclaredEngine == "" {
		return nil, "", fmt.Errorf("%s: a native module must declare its Dagger version, such as dagger = \"vX.Y.Z\" under [imports.Dagger]", configPath)
	}
	deps, err := ModuleDependencies(configPath, ".", data)
	return deps, versions.DeclaredEngine, err
}

// ModuleDependencies reads the dependencies a dang.toml, data, at configPath
// (used in errors) declares: the modules tables of the import that declares
// the Dagger version, each named by its key. A relative source is relative to
// the file, whose directory is dir relative to the module directory, so it is
// rebased onto the module directory, as dependency sources are. A file
// outside the module has no such directory (dir is ""), so a relative source
// is refused.
func ModuleDependencies(configPath, dir string, data []byte) ([]*modules.ModuleConfigDependency, error) {
	var raw struct {
		Imports map[string]struct {
			Dagger  dang.DaggerSource `toml:"dagger"`
			Modules map[string]struct {
				Source string `toml:"source"`
				Pin    string `toml:"pin"`
			} `toml:"modules"`
		} `toml:"imports"`
	}
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", configPath, err)
	}

	var declaredBy string
	var deps []*modules.ModuleConfigDependency
	for _, name := range slices.Sorted(maps.Keys(raw.Imports)) {
		imp := raw.Imports[name]
		if len(imp.Modules) == 0 {
			continue
		}
		if declaredBy != "" {
			return nil, fmt.Errorf("%s: imports %q and %q both declare modules; declare them under one import", configPath, declaredBy, name)
		}
		if imp.Dagger.VersionString() == "" {
			return nil, fmt.Errorf("%s: import %q declares modules but no Dagger version", configPath, name)
		}
		declaredBy = name
		for _, modName := range slices.Sorted(maps.Keys(imp.Modules)) {
			mod := imp.Modules[modName]
			if strings.TrimSpace(mod.Source) == "" {
				return nil, fmt.Errorf("%s: module %q declares no source", configPath, modName)
			}
			source := mod.Source
			if workspace.IsLocalRef(source, mod.Pin) {
				switch {
				case path.IsAbs(source):
					return nil, fmt.Errorf("%s: module %q has an absolute source; use a path relative to the file", configPath, modName)
				case dir == "":
					return nil, fmt.Errorf("%s: module %q has a relative source, which only a %s inside the module can declare", configPath, modName, ConfigFilename)
				case dir != ".":
					source = path.Join(dir, source)
					if !strings.HasPrefix(source, "../") {
						source = "./" + source
					}
				}
			}
			deps = append(deps, &modules.ModuleConfigDependency{
				Name:   modName,
				Source: source,
				Pin:    mod.Pin,
			})
		}
	}
	return deps, nil
}

// dangMajorMinor matches the major.minor of a version as dang.toml writes it.
var dangMajorMinor = regexp.MustCompile(`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)`)

// dangVersionTooNew reports whether s is a Dang version newer than this
// engine's Dang implements, and its major.minor.
func dangVersionTooNew(s string) (dang.Version, bool) {
	m := dangMajorMinor.FindStringSubmatch(s)
	if m == nil {
		return dang.Version{}, false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return dang.Version{}, false
	}
	minor, err := strconv.Atoi(m[2])
	if err != nil {
		return dang.Version{}, false
	}
	v := dang.Version{Major: major, Minor: minor}
	if v.IsZero() {
		return v, false
	}
	return v, dang.CurrentVersion.Before(v)
}

// ContextWithDangVersion sets the Dang version of a module's source, version
// as ModuleSource.DangVersion holds it (empty: Dang's own default).
func ContextWithDangVersion(ctx context.Context, version string) (context.Context, error) {
	if version == "" {
		return ctx, nil
	}
	v, err := dang.ParseVersion(version)
	if err != nil {
		return ctx, fmt.Errorf("module Dang version: %w", err)
	}
	return dang.ContextWithVersion(ctx, v), nil
}

// contextWithEntrypointVersion sets the Dang version of an entrypoint's
// source. The driver evaluates a copy of the entrypoint files that no
// dang.toml governs, so the pin decides their version.
func contextWithEntrypointVersion(ctx context.Context, version string) (context.Context, error) {
	v, err := parseEntrypointDangVersion(version)
	if err != nil {
		return ctx, err
	}
	return dang.ContextWithVersion(ctx, v), nil
}

// parseEntrypointDangVersion parses an entrypoint's Dang version as
// ModuleSource.DangVersion holds it; empty is DefaultEntrypointDangVersion.
func parseEntrypointDangVersion(version string) (dang.Version, error) {
	if version == "" {
		return DefaultEntrypointDangVersion, nil
	}
	v, err := dang.ParseVersion(version)
	if err != nil {
		return dang.Version{}, fmt.Errorf("module entrypoint Dang version: %w", err)
	}
	return v, nil
}
