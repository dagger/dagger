// Package helmchart contains e2e contract tests for rendering and packaging
// Dagger's Helm chart. Installing it into a cluster is tested in ../helm, which
// builds the CLI from the repository.
//
//go:test:include ../../helm/dagger
package helmchart

import (
	"context"
	"strings"
	"testing"

	"dagger.io/dagger"
)

const (
	chartPath       = "helm/dagger"
	helmImage       = "cgr.dev/chainguard/wolfi-base:latest@sha256:349d1adbd25aa286f696c7b98fecf82e61949dffb6bc10f408958125ef678464"
	testEngineImage = "registry.dagger.io/engine:main"
)

func TestCustomProbes(t *testing.T) {
	ctx := t.Context()
	dag := connect(t)

	customValues := `
engine:
  readinessProbeSettings:
    exec:
      command:
        - sh
        - -c
        - "echo ready"
    initialDelaySeconds: 10
    periodSeconds: 20
  livenessProbeSettings:
    exec:
      command:
        - sh
        - -c
        - "echo alive"
    initialDelaySeconds: 15
    periodSeconds: 30
`

	out, err := helmContainer(dag).
		WithNewFile("/tmp/custom-probes.yaml", customValues).
		WithExec([]string{"helm", "template", ".", "-f", "/tmp/custom-probes.yaml"}).
		Stdout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "echo ready") {
		t.Fatalf("custom readiness probe command not found in rendered template")
	}
	if !strings.Contains(out, "echo alive") {
		t.Fatalf("custom liveness probe command not found in rendered template")
	}
	if strings.Contains(out, "dagger core version") {
		t.Fatalf("default probe command still present after override")
	}
}

// TestGracefulStopTimeout checks that the chart gives the engine a stop budget
// that ends before the kubelet kills it at terminationGracePeriodSeconds, and
// leaves the flag alone where the user sets it or the engine may predate it.
func TestGracefulStopTimeout(t *testing.T) {
	dag := connect(t)

	for _, test := range []struct {
		name      string
		setValues []string
		want      string // "" when the chart must not pass the flag
	}{
		{name: "default", want: "--graceful-stop-timeout=270s"},
		{
			name:      "longer grace period",
			setValues: []string{"engine.terminationGracePeriodSeconds=600"},
			want:      "--graceful-stop-timeout=570s",
		},
		{
			name:      "margin for a preStop hook",
			setValues: []string{"engine.gracefulStopMarginSeconds=90"},
			want:      "--graceful-stop-timeout=210s",
		},
		{
			name:      "statefulset",
			setValues: []string{"engine.kind=StatefulSet"},
			want:      "--graceful-stop-timeout=270s",
		},
		{
			name:      "explicit duration",
			setValues: []string{"engine.gracefulStopTimeout=4m"},
			want:      "--graceful-stop-timeout=4m",
		},
		{
			name:      "pinned engine image",
			setValues: []string{"engine.image.ref=" + testEngineImage},
		},
		{
			name:      "disabled",
			setValues: []string{"engine.gracefulStopTimeout="},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := []string{"helm", "template", "."}
			for _, value := range test.setValues {
				args = append(args, "--set="+value)
			}
			out, err := helmContainer(dag).WithExec(args).Stdout(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Count(out, "--graceful-stop-timeout")
			switch {
			case test.want == "" && got != 0:
				t.Fatalf("chart passed --graceful-stop-timeout %d times, want none", got)
			case test.want != "" && (got != 1 || !strings.Contains(out, `"`+test.want+`"`)):
				t.Fatalf("chart passed --graceful-stop-timeout %d times, want %q once", got, test.want)
			}
		})
	}

	t.Run("flag in engine.args", func(t *testing.T) {
		out, err := helmContainer(dag).
			WithExec([]string{"helm", "template", ".", "--set=engine.args[0]=--graceful-stop-timeout=4m"}).
			Stdout(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(out, "--graceful-stop-timeout"); got != 1 {
			t.Fatalf("chart passed --graceful-stop-timeout %d times, want only the user's", got)
		}
	})

	t.Run("budget in engine.configJson", func(t *testing.T) {
		values := "engine:\n  configJson: |\n    {\"shutdown\":{\"gracefulStopTimeout\":\"2m\"}}\n"
		out, err := helmContainer(dag).
			WithNewFile("/tmp/stop-budget.yaml", values).
			WithExec([]string{"helm", "template", ".", "-f", "/tmp/stop-budget.yaml"}).
			Stdout(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "--graceful-stop-timeout") {
			t.Fatal("chart passed --graceful-stop-timeout over the engine config's budget")
		}
	})

	t.Run("margin not below the grace period", func(t *testing.T) {
		_, err := helmContainer(dag).
			WithExec([]string{"helm", "template", ".", "--set=engine.gracefulStopMarginSeconds=300"}).
			Sync(t.Context())
		if err == nil {
			t.Fatal("chart rendered a stop budget that is not positive")
		}
	})
}

func TestPackageDryRun(t *testing.T) {
	ctx := t.Context()
	dag := connect(t)

	_, err := helmContainer(dag).
		WithExec([]string{"helm", "package", "."}).
		Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
}

func connect(t *testing.T) *dagger.Client {
	t.Helper()

	// The client's session ends with the context it connects with, and the
	// test's context ends before its cleanups run, including the Close below.
	// Cancelling this one is the last cleanup, so a failed Connect, which
	// registers no Close, still ends its session.
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	dag, err := dagger.Connect(ctx)
	if err != nil {
		t.Fatalf("connect to dagger: %v", err)
	}
	t.Cleanup(func() {
		if err := dag.Close(); err != nil {
			t.Errorf("close dagger client: %v", err)
		}
	})
	return dag
}

func helmContainer(dag *dagger.Client) *dagger.Container {
	chart := dag.CurrentWorkspace().
		Directory("/", dagger.WorkspaceDirectoryOpts{Include: []string{chartPath}}).
		Directory(chartPath)

	return dag.Container().
		From(helmImage).
		WithExec([]string{"apk", "add", "--no-cache", "helm-3~3.19.2", "kubectl"}).
		WithDirectory("/dagger-helm", chart).
		WithWorkdir("/dagger-helm")
}
