package main

import (
	"context"

	"dagger.io/dagger/core"

	"dagger/python-client-dev/internal/dagger"
	enginedev "dagger/python-client-dev/internal/dagger/clients/engine-dev"
	"dagger/python-client-dev/internal/dagger/clients/pytest"
)

type TestForPythonVersion struct {
	// The container to run the tests in, without a Dagger engine
	// +private
	BaseContainer *dagger.Container
	// The dev engine the tests reach. Run installs its client, and so builds
	// and runs it: making the suite's checks does neither.
	// +private
	Dev *enginedev.EngineDev
	// The python version to test against
	// +private
	Version string
}

// Run python slow tests
// +check
func (t *TestForPythonVersion) Slow(ctx context.Context) error {
	return t.Run(ctx, []string{"-Wd", "-l", "-m", "slow and not provision"})
}

// Run python unit tests
// +check
func (t *TestForPythonVersion) Unit(ctx context.Context) error {
	return t.Run(ctx, []string{"-m", "not slow and not provision"})
}

// Run the pytest command.
func (t *TestForPythonVersion) Run(
	ctx context.Context,
	// Arguments to pass to pytest
	args []string,
) error {
	// Of pytest only its OpenTelemetry plugin is used, which reads none of the
	// sources pytest takes from a workspace: it gets an empty one.
	ctr := pytest.New(core.NewDirectory().AsWorkspace()).
		InstallPytestOtel(
			// Make the venv for this Python version before the plugin goes in:
			// otherwise `uv run` replaces the venv, and the plugin with it.
			installClient(t.Dev, t.BaseContainer).
				WithEnvVariable("UV_PYTHON", t.Version).
				WithExec(uv("sync")),
			pytest.PytestInstallPytestOtelOpts{
				Runner:    pytest.PytestRunnerUv,
				EnvTarget: pytest.PytestEnvTargetVenv,
			})
	// The tests must reach the dev engine that installClient configures, not
	// the engine running this exec: unset the session it gives every exec.
	_, err := ctr.
		WithExec(append([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN", "uv", "run", "pytest"}, args...)).
		Sync(ctx)
	return err
}
