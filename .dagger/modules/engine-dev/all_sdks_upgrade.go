package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"

	"dagger.io/dagger/core"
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

// greetSmokes give the module of each SDK a function greet that returns the
// output of greetings.hello through the module's client: in a file of its own,
// or in the file the release made, before the last occurrence of before.
var greetSmokes = []struct{ sdk, file, before, code string }{
	{"dang", "main.dang", "}", `  pub greet: String! {
    greetings.hello.stdout
  }
`},
	{"go", "upgrade_smoke.go", "", `package my_go_mod

import (
	"context"

	"dagger/my-go-mod/internal/dagger/clients/greetings"
)

func (m *MyGoMod) Greet(ctx context.Context) (string, error) {
	return greetings.New().Hello().Stdout(ctx)
}
`},
	{"typescript", "src/index.ts", "}", `
  @func()
  async greet(): Promise<string> {
    const { greetings } = await import("@dagger.io/greetings")
    return greetings().hello().stdout()
  }
`},
	{"python", "src/my_python_mod/__init__.py", "\n", `

    @function
    async def greet(self) -> str:
        from dagger_clients.greetings import greetings

        return await greetings().hello().stdout()`},
	{"java", "src/main/java/io/dagger/modules/myjavamod/MyJavaMod.java", "}", `
  @Function
  public String greet() throws ExecutionException, DaggerQueryException, InterruptedException {
    return io.dagger.client.modules.greetings.Greetings.greetings().hello().stdout();
  }
`},
	{"ruby", "lib/my_ruby_mod.rb", "end", `
  function "Greet through the client of greetings."
  #: () -> String
  def greet
    greetings.hello.stdout
  end
`},
	{"php", "src/MyPhpMod.php", "}", `
    #[DaggerFunction]
    public function greet(): string
    {
        return \Dagger\Clients\Greetings\Client::greetings()->hello()->stdout();
    }
`},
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
	return fmt.Errorf("this source's engine and CLI regenerate the modules that %s generates differently, after the accepted patches:\n%s\nIf the difference is intended, write the patch and name it in the release-note entry of the change, under custom:, as Accepts: <patch file name>:\n  dagger api call engine-dev all-sdks-upgrade-changes as-patch export --path %s/%s-<topic>.patch", release, patch, allSdksUpgradeAccepted, release)
}

// The changes that this source's engine and CLI make to what the newest
// release generates, from the result of the patches already accepted: the
// patch that accepts them is their asPatch. The release's CLI and engine make
// a workspace with the dagger.io/sdk modules of seven SDKs at their newest
// versions, a Dang module greetings, and a module of each SDK with a client of
// greetings, whose function greet calls greetings.hello. This source's CLI and
// engine call greet in each module, then regenerate the workspace.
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
	old := client.
		WithServiceBinding("dagger-engine", engine).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", fmt.Sprintf("tcp://dagger-engine:%d", engineServicePort)).
		WithFile(settings.DaggerCLIPath, image.File(settings.DaggerCLIPath)).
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
	for _, smoke := range greetSmokes {
		file := "/ws/.dagger/modules/my-" + smoke.sdk + "-mod/" + smoke.file
		code := smoke.code
		if smoke.before != "" {
			made, err := old.File(file).Contents(ctx)
			if err != nil {
				return nil, err
			}
			at := strings.LastIndex(made, smoke.before)
			if at < 0 {
				return nil, fmt.Errorf("%s: %s, as %s makes it, has no %q to add greet before", smoke.sdk, smoke.file, release, smoke.before)
			}
			code = made[:at] + smoke.code + made[at:]
		}
		old = old.WithNewFile(file, code)
	}
	// greet's entrypoints are the release's too, so the calls below run only
	// what the release generated.
	run("/ws", "--progress=report", "generate", "-y", "dag://#WorkspaceSDK.generate")
	generated := old.Directory("/ws")

	current, err := dev.InstallClient(ctx, client, nil)
	if err != nil {
		return nil, err
	}
	current = current.WithDirectory("/ws", generated).WithWorkdir("/ws")

	greets := make([]error, len(greetSmokes))
	var calls sync.WaitGroup
	for i, smoke := range greetSmokes {
		calls.Go(func() {
			out, err := current.
				WithWorkdir("/ws/.dagger/modules/my-" + smoke.sdk + "-mod").
				WithExec(withoutOuterSession("dagger", "--progress=report", "-m", ".", "call", "greet")).
				Stdout(ctx)
			if err != nil {
				greets[i] = fmt.Errorf("%s: calling greetings.hello with the client %s generated: %w", smoke.sdk, release, err)
			} else if got := strings.TrimSpace(out); got != "Hello, world!" {
				greets[i] = fmt.Errorf("%s: calling greetings.hello with the client %s generated returned %q, want %q", smoke.sdk, release, got, "Hello, world!")
			}
		})
	}
	calls.Wait()
	if err := errors.Join(greets...); err != nil {
		return nil, err
	}

	regenerated := current.
		WithExec(withoutOuterSession("dagger", "--progress=report", "generate", "-y", "dag://#WorkspaceSDK.generate")).
		Directory("/ws")
	accepted := client.
		WithDirectory("/ws", generated).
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
	return regenerated.WithoutDirectory(".git").Changes(accepted.WithoutDirectory(".git")), nil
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
