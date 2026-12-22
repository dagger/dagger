package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"dagger.io/dagger/core"
	toml "github.com/pelletier/go-toml"
	"golang.org/x/mod/semver"

	"dagger/engine-dev/internal/dagger"
	"dagger/engine-dev/internal/dagger/clients/changie"
	"dagger/engine-dev/internal/dagger/clients/wolfi"
)

var allSdks = []string{"dang", "go", "typescript", "python", "java", "ruby", "php"}

const greetingsModule = `type Greetings {
  pub hello(name: String! = "world"): Container! {
    container.from("alpine:3.22").withExec(["echo", "Hello, " + name + "!"])
  }
}
`

// smokes give the module of each SDK a function greet that returns the output
// of greetings.hello through the module's client, and a function mount that
// mounts the workspace it takes in a container of the core API: in a file of
// their own, or in the file the release made, before the last occurrence of
// before.
var smokes = []struct{ sdk, file, before, code string }{
	{"dang", "main.dang", "}", `  pub greet: String! {
    greetings.hello.stdout
  }

  pub mount(ws: Workspace!): Container! {
    container.from("alpine:3.22").withMountedDirectory("/ws", ws.directory("/"))
  }
`},
	{"go", "upgrade_smoke.go", "", `package my_go_mod

import (
	"context"

	"dagger.io/dagger/core"

	"dagger/my-go-mod/internal/dagger/clients/greetings"
)

func (m *MyGoMod) Greet(ctx context.Context) (string, error) {
	return greetings.New().Hello().Stdout(ctx)
}

func (m *MyGoMod) Mount(ws *core.Workspace) *core.Container {
	return core.NewContainer().From("alpine:3.22").WithMountedDirectory("/ws", ws.Directory("/"))
}
`},
	{"typescript", "src/index.ts", "}", `
  @func()
  async greet(): Promise<string> {
    const { greetings } = await import("@dagger.io/greetings")
    return greetings().hello().stdout()
  }

  @func()
  mount(ws: Workspace): Container {
    return core.container().from("alpine:3.22").withMountedDirectory("/ws", ws.directory("/"))
  }
`},
	{"python", "src/my_python_mod/__init__.py", "\n", `

    @function
    async def greet(self) -> str:
        from dagger_clients.greetings import greetings

        return await greetings().hello().stdout()

    @function
    def mount(self, ws: Workspace) -> Container:
        return core().container().from_("alpine:3.22").with_mounted_directory("/ws", ws.directory("/"))`},
	{"java", "src/main/java/io/dagger/modules/myjavamod/MyJavaMod.java", "}", `
  @Function
  public String greet() throws ExecutionException, DaggerQueryException, InterruptedException {
    return io.dagger.client.modules.greetings.Greetings.greetings().hello().stdout();
  }

  @Function
  public Container mount(Workspace ws) {
    return core().container().from("alpine:3.22").withMountedDirectory("/ws", ws.directory("/"));
  }
`},
	{"ruby", "lib/my_ruby_mod.rb", "end", `
  function "Greet through the client of greetings."
  #: () -> String
  def greet
    greetings.hello.stdout
  end

  function "Mount the workspace in a container."
  #: (ws: Dagger::Clients::Core::Workspace) -> Dagger::Clients::Core::Container
  def mount(ws:)
    core.container.from(address: "alpine:3.22").with_mounted_directory(path: "/ws", source: ws.directory(path: "/"))
  end
`},
	{"php", "src/MyPhpMod.php", "}", `
    #[DaggerFunction]
    public function greet(): string
    {
        return \Dagger\Clients\Greetings\Client::greetings()->hello()->stdout();
    }

    #[DaggerFunction]
    public function mount(Workspace $ws): Container
    {
        return core()->container()->from('alpine:3.22')->withMountedDirectory('/ws', $ws->directory('/'));
    }
`},
}

// legacyGoModule is a Go module on an old engineVersion, v1.0.0-beta.21. `module
// init` always makes a module for the engine's own version, so the check writes
// this module's files itself and adds its scope to dagger.toml. The release's
// engine generates it with the other modules and this source's regenerates it,
// so the check covers what an engine writes for a module of an old
// engineVersion, such as its go.mod.
const legacyGoModule = "my-go-legacy-mod"

var legacyGoModuleFiles = []struct{ file, content string }{
	{"dagger-module.toml", `name = "my-go-legacy-mod"
engineVersion = "v1.0.0-beta.21"

[runtime]
source = "go"
`},
	{"go.mod", `module dagger/my-go-legacy-mod

go 1.23
`},
	{"main.go", `package main

type MyGoLegacyMod struct{}

// Echo returns the message unchanged
func (m *MyGoLegacyMod) Echo(msg string) string {
	return msg
}
`},
}

// repositoryDir is the directory of the compared files that holds what the
// repository's own scopes generate.
const repositoryDir = "dagger-workspace"

// repositoryScopes are the scopes of the repository's own dagger.toml, by SDK,
// that the check regenerates beside the modules it makes. The repository's
// settings for them are the ones the check uses, so a change to an engine that
// would leave the repository's generated files stale fails here, in the pull
// request that makes it. Each scope covers a use of an SDK that the modules the
// check makes do not, and that the other scopes here do not either.
var repositoryScopes = map[string][]string{
	"dang": {
		// A Dang module whose client is a module of another repository.
		".dagger/modules/cni-plugins",
	},
	"go": {
		// A Go module with engineVersion v0.20.6 and a client of a local and of a
		// remote module. The engine's code generation writes its go.mod, go.sum
		// and main.go, so a change to what that code pins reaches it, as a bump
		// of otel-go did.
		"dagql/idtui/viztest",
		// A Go module with a Dang entrypoint and unified clients, whose clients
		// are modules of other repositories.
		".dagger/modules/cli-dev",
		// The same settings with local clients, Dang and Go modules among them.
		// It is the module that holds this check.
		".dagger/modules/engine-dev",
	},
}

// repositoryExclude filters the repository down to the files that those scopes
// generate from: the engine's source that the Go modules among them import, the
// viztest module that the engine's source leaves out, and the local modules
// that engine-dev has clients of.
var repositoryExclude = append(slices.Clone(engineSourceExclude),
	"!dagql/idtui/viztest",
	"!.dagger/modules/changie",
	"!.dagger/modules/cli-dev",
	"!.dagger/modules/cni-plugins",
	"!.dagger/modules/engine-dev",
	"!.dagger/modules/python-client-payload",
	"!.dagger/modules/qemu",
	"!.dagger/modules/sshfs",
	"!.dagger/modules/tini",
)

// repositoryInputs are the files that the comparison of the repository's own
// scopes starts from: the repository's files that repositoryExclude keeps, a
// dagger.toml that holds only repositoryScopes with the entries the
// repository's own has for them, and the repository's dagger.lock. The lock
// pins what the dagger.toml leaves to resolve, such as the main branch of the
// Dang SDK, so that both engines use the same SDKs.
func repositoryInputs(ctx context.Context, ws *dagger.Workspace) (*dagger.Directory, error) {
	data, err := ws.File("/dagger.toml").Contents(ctx)
	if err != nil {
		return nil, err
	}
	config, err := repositoryConfig(data)
	if err != nil {
		return nil, err
	}
	return ws.Directory("/", dagger.WorkspaceDirectoryOpts{Exclude: repositoryExclude}).
		WithNewFile("dagger.toml", config).
		WithFile("dagger.lock", ws.File("/dagger.lock")), nil
}

// repositoryConfig is the dagger.toml of repositoryScopes, picked from the
// repository's own: its tables for the scopes, for the modules of their SDKs
// and for those SDKs.
func repositoryConfig(data string) (string, error) {
	repo, err := toml.Load(data)
	if err != nil {
		return "", fmt.Errorf("parse dagger.toml: %w", err)
	}
	picked, err := toml.TreeFromMap(map[string]any{})
	if err != nil {
		return "", err
	}
	table := func(path ...string) (*toml.Tree, error) {
		t, ok := repo.GetPath(path).(*toml.Tree)
		if !ok {
			return nil, fmt.Errorf("dagger.toml has no table [%s], which the check regenerates: update repositoryScopes", strings.Join(path, "."))
		}
		return t, nil
	}
	for _, sdk := range slices.Sorted(maps.Keys(repositoryScopes)) {
		module, _ := repo.GetPath([]string{"sdks", sdk, "module"}).(string)
		if module == "" {
			return "", fmt.Errorf("dagger.toml has no module for the SDK %q, which the check regenerates: update repositoryScopes", sdk)
		}
		picked.SetPath([]string{"sdks", sdk, "module"}, module)
		paths := [][]string{{"modules", module}}
		for _, scope := range repositoryScopes[sdk] {
			paths = append(paths, []string{"sdks", sdk, "scopes", scope})
		}
		for _, path := range paths {
			t, err := table(path...)
			if err != nil {
				return "", err
			}
			picked.SetPath(path, t)
		}
	}
	return picked.ToTomlString()
}

// repositoryOutputs are the files that regenerating the repository's own scopes
// leaves, to compare: the scopes and the files of the workspace itself, not the
// rest of the repository.
func repositoryOutputs(repository *dagger.Directory) *dagger.Directory {
	include := []string{"dagger.toml", "dagger.lock"}
	for _, scopes := range repositoryScopes {
		for _, scope := range scopes {
			include = append(include, scope+"/**")
		}
	}
	return repository.Filter(dagger.DirectoryFilterOpts{Include: include})
}

const allSdksUpgradeAccepted = ".dagger/accepted/all-sdks-upgrade"

// What the newest release generates stays up to date after an upgrade to this
// source's engine and CLI, but for the differences that a patch in
// .dagger/accepted/all-sdks-upgrade accepts and an unreleased release-note
// entry names. The release is the newest below internal/version/VERSION, as
// for test-released-schema.
// +check
func (dev *EngineDev) AllSdksUpgrade(ctx context.Context, ws *dagger.Workspace) error {
	release, err := dev.releaseBefore(ctx)
	if err != nil {
		return err
	}
	paths, err := acceptedDifferences(ws).Glob(ctx, allSdksUpgradeAccepted+"/*.patch")
	if err != nil {
		return err
	}
	var patches, stale []string
	for _, p := range paths {
		name := path.Base(p)
		patches = append(patches, name)
		if !strings.HasPrefix(name, release+"-") {
			stale = append(stale, name)
		}
	}
	if len(stale) > 0 {
		return fmt.Errorf("%s holds patches for a release other than %s, the newest release: %s. Delete them: the pull request that moves internal/version/VERSION to the next release deletes them", allSdksUpgradeAccepted, release, strings.Join(stale, ", "))
	}
	if len(patches) > 0 {
		if err := changie.New(ws, changie.ChangieOpts{UnreleasedOnly: true}).RequireAccepted(ctx, patches); err != nil {
			return err
		}
	}
	changes, err := dev.AllSdksUpgradeChanges(ctx, ws)
	if err != nil {
		return err
	}
	empty, err := changes.IsEmpty(ctx)
	if err != nil {
		return err
	}
	if empty {
		return nil
	}
	patch, err := changes.AsPatch().Contents(ctx)
	if err != nil {
		return err
	}
	return fmt.Errorf("this source's engine and CLI regenerate the modules and the repository scopes that %s generates differently, after the accepted patches:\n%s\nIf the difference is intended, write the patch and name it in the release-note entry of the change, under custom:, as Accepts: <patch file name>:\n  dagger api call engine-dev all-sdks-upgrade-changes as-patch export --path %s/%s-<topic>.patch", release, patch, allSdksUpgradeAccepted, release)
}

// The changes that this source's engine and CLI make to what the newest
// release generates, from the result of the patches already accepted: the
// patch that accepts them is their asPatch. The release's CLI and engine make
// a workspace with the dagger.io/sdk modules of seven SDKs at their newest
// versions, a Dang module greetings, and a module of each SDK with a client of
// greetings, whose function greet calls greetings.hello and whose function
// mount mounts the workspace in a container. The workspace also holds a Go
// module on an old engineVersion, with no client. This source's CLI and engine
// call greet and mount in each module of an SDK, then regenerate the workspace.
// The release's CLI and engine also regenerate the repository's own files for
// repositoryScopes, and this source's CLI and engine regenerate the result:
// their files are in the changes under dagger-workspace/.
func (dev *EngineDev) AllSdksUpgradeChanges(ctx context.Context, ws *dagger.Workspace) (*dagger.Changeset, error) {
	release, err := dev.releaseBefore(ctx)
	if err != nil {
		return nil, err
	}
	image := core.NewContainer().From(engineImageRepo + ":" + release)
	engine := image.
		WithExposedPort(engineServicePort, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		WithMountedCache(settings.EngineDefaultStateDir, core.NewCacheVolume("all-sdks-upgrade-"+rand.Text()), dagger.ContainerWithMountedCacheOpts{
			Sharing: dagger.CacheSharingModeLocked,
		}).
		AsService(dagger.ContainerAsServiceOpts{
			Args: []string{
				"--addr", fmt.Sprintf("tcp://0.0.0.0:%d", engineServicePort),
				"--network-name", "dagger-dev",
				"--network-cidr", dev.NetworkCidr(),
			},
			UseEntrypoint:            true,
			InsecureRootCapabilities: true,
		})
	client := wolfi.New().Container(wolfi.WolfiContainerOpts{Packages: []string{"git"}})
	released := client.
		WithServiceBinding("dagger-engine", engine).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", fmt.Sprintf("tcp://dagger-engine:%d", engineServicePort)).
		WithFile(settings.DaggerCLIPath, image.File(settings.DaggerCLIPath))
	old := released.
		WithWorkdir("/ws").
		WithExec([]string{"git", "init"})
	run := func(dir string, args ...string) {
		old = old.WithWorkdir(dir).WithExec(withoutOuterSession(append([]string{"dagger"}, args...)...))
	}
	run("/ws", "init")
	for _, sdk := range allSdks {
		run("/ws", "install", "dagger.io/sdk/"+sdk)
	}
	run("/ws", "module", "init", "dang", "--path", "modules/greetings", "-y")
	old = old.WithNewFile("modules/greetings/main.dang", greetingsModule)
	for _, sdk := range allSdks {
		name := "my-" + sdk + "-mod"
		run("/ws", "module", "init", sdk, "--name", name, "-y")
		run("/ws/.dagger/modules/"+name, "module", "client", "add", "../../../modules/greetings", "--sdk="+sdk, "-y")
	}
	for _, smoke := range smokes {
		file := "/ws/.dagger/modules/my-" + smoke.sdk + "-mod/" + smoke.file
		code := smoke.code
		if smoke.before != "" {
			made, err := old.File(file).Contents(ctx)
			if err != nil {
				return nil, err
			}
			at := strings.LastIndex(made, smoke.before)
			if at < 0 {
				return nil, fmt.Errorf("%s: %s, as %s makes it, has no %q to add greet and mount before", smoke.sdk, smoke.file, release, smoke.before)
			}
			code = made[:at] + smoke.code + made[at:]
		}
		old = old.WithNewFile(file, code)
	}
	for _, f := range legacyGoModuleFiles {
		old = old.WithNewFile("/ws/.dagger/modules/"+legacyGoModule+"/"+f.file, f.content)
	}
	config, err := old.File("/ws/dagger.toml").Contents(ctx)
	if err != nil {
		return nil, err
	}
	old = old.WithNewFile("/ws/dagger.toml", strings.TrimRight(config, "\n")+"\n\n[sdks.go.scopes.\".dagger/modules/"+legacyGoModule+"\"]\nis-module = true\n")
	// The entrypoints of greet and mount are the release's too, so the calls
	// below run only what the release generated.
	run("/ws", "--progress=report", "generate", "-y", "dag://#WorkspaceSDK.generate")
	generated := old.Directory("/ws")

	current, err := dev.InstallClient(ctx, client, nil)
	if err != nil {
		return nil, err
	}

	// The repository's own scopes are regenerated in parallel with the rest, so
	// that the check takes about as long as its longest part: the release's
	// engine generates them while it generates the workspace and this source's
	// engine builds, and this source's engine regenerates them while it calls
	// the modules and regenerates the workspace. A failure ends this work.
	repository, err := repositoryInputs(ctx, ws)
	if err != nil {
		return nil, err
	}
	generate := withoutOuterSession("dagger", "--progress=report", "generate", "-y", "dag://#WorkspaceSDK.generate")
	repositoryGenerated := released.
		WithDirectory("/repo", repository).
		WithWorkdir("/repo").
		WithExec([]string{"git", "init"}).
		WithExec(generate).
		Directory("/repo")
	repositoryRegenerated := current.
		WithDirectory("/repo", repositoryGenerated).
		WithWorkdir("/repo").
		WithExec(generate).
		Directory("/repo")
	repositoryCtx, cancel := context.WithCancel(ctx)
	var repositoryWork sync.WaitGroup
	defer repositoryWork.Wait()
	defer cancel()
	var repositoryErr error
	repositoryWork.Go(func() {
		if _, err := repositoryRegenerated.Sync(repositoryCtx); err != nil {
			repositoryErr = fmt.Errorf("regenerating the repository's scopes, as %s generated them, with this source's engine and CLI: %w", release, err)
		}
	})

	current = current.WithDirectory("/ws", generated).WithWorkdir("/ws")

	failed := make([]error, len(smokes))
	var calls sync.WaitGroup
	for i, smoke := range smokes {
		calls.Go(func() {
			mod := current.WithWorkdir("/ws/.dagger/modules/my-" + smoke.sdk + "-mod")
			out, err := mod.WithExec(withoutOuterSession("dagger", "--progress=report", "-m", ".", "call", "greet")).Stdout(ctx)
			if err != nil {
				failed[i] = fmt.Errorf("%s: calling greetings.hello with the client %s generated: %w", smoke.sdk, release, err)
				return
			}
			if got := strings.TrimSpace(out); got != "Hello, world!" {
				failed[i] = fmt.Errorf("%s: calling greetings.hello with the client %s generated returned %q, want %q", smoke.sdk, release, got, "Hello, world!")
				return
			}
			out, err = mod.WithExec(withoutOuterSession("dagger", "--progress=report", "-m", ".", "call", "mount", "directory", "--path=/ws", "entries")).Stdout(ctx)
			if err != nil {
				failed[i] = fmt.Errorf("%s: calling mount as %s generated it: %w", smoke.sdk, release, err)
			} else if strings.TrimSpace(out) == "" {
				failed[i] = fmt.Errorf("%s: mount, as %s generated it, mounted an empty workspace", smoke.sdk, release)
			}
		})
	}
	calls.Wait()
	if err := errors.Join(failed...); err != nil {
		return nil, err
	}
	repositoryWork.Wait()
	if repositoryErr != nil {
		return nil, repositoryErr
	}

	regenerated := current.
		WithExec(withoutOuterSession("dagger", "--progress=report", "generate", "-y", "dag://#WorkspaceSDK.generate")).
		Directory("/ws")
	accepted := client.
		WithDirectory("/ws", generated.WithDirectory(repositoryDir, repositoryOutputs(repositoryGenerated))).
		WithMountedDirectory("/accepted", acceptedDifferences(ws)).
		WithWorkdir("/ws").
		WithEnvVariable("RELEASE", release).
		WithExec([]string{"sh", "-c", `for patch in /accepted/` + allSdksUpgradeAccepted + `/*.patch; do
  [ -e "$patch" ] || continue
  git apply --whitespace=nowarn "$patch" || {
    echo "$(basename "$patch") no longer applies to what $RELEASE generates, after the patches before it in name order. Remove it with git rm, then write it again with all-sdks-upgrade-changes." >&2
    exit 1
  }
done`}).
		Directory("/ws")
	// The CLIs may refresh the index of the workspace's Git repository.
	return regenerated.WithoutDirectory(".git").WithDirectory(repositoryDir, repositoryOutputs(repositoryRegenerated)).Changes(accepted.WithoutDirectory(".git")), nil
}

func acceptedDifferences(ws *dagger.Workspace) *dagger.Directory {
	return ws.Directory("/", dagger.WorkspaceDirectoryOpts{Include: []string{allSdksUpgradeAccepted + "/*.patch"}})
}

// releaseBefore is the newest release below this source's
// internal/version/VERSION.
func (dev *EngineDev) releaseBefore(ctx context.Context) (string, error) {
	next, err := dev.Source.File("internal/version/VERSION").Contents(ctx)
	if err != nil {
		return "", err
	}
	next = strings.TrimSpace(next)
	tags, err := core.Git("https://github.com/dagger/dagger").Tags(ctx, core.GitRepositoryTagsOpts{Patterns: []string{"refs/tags/v*"}})
	if err != nil {
		return "", err
	}
	latest := ""
	for _, tag := range tags {
		if releaseVersion(tag) && semver.Compare(tag, next) < 0 && semver.Compare(tag, latest) > 0 {
			latest = tag
		}
	}
	if latest == "" {
		return "", fmt.Errorf("github.com/dagger/dagger has no release tag below %s", next)
	}
	return latest, nil
}
