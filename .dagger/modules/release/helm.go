package main

import (
	"context"
	"strings"

	"dagger/release/internal/dagger"
	"dagger/release/internal/dagger/clients/wolfi"

	"dagger.io/dagger/core"
	"helm.sh/helm/v3/pkg/chart"
	"sigs.k8s.io/yaml"
)

// Helm chart versioning and publication live in release now. The former
// helm-dev module only covers chart checks, so release owns the artifact path
// directly instead of depending on a separate toolchain for these steps.
func helmChartSource(ws *dagger.Workspace) *dagger.Directory {
	return ws.
		Directory("/", dagger.WorkspaceDirectoryOpts{Include: []string{"helm/dagger"}}).
		Directory("helm/dagger")
}

func helmChart(source *dagger.Directory) *dagger.Container {
	return wolfi.New().
		Container(wolfi.WolfiContainerOpts{
			Packages: []string{
				"helm-3~3.19.2",
			},
		}).
		WithDirectory("/dagger-helm", source).
		WithWorkdir("/dagger-helm")
}

func helmSetVersion(ctx context.Context, source *dagger.Directory, version string) (*dagger.File, error) {
	chartYaml, err := source.File(helmChartFile).Contents(ctx)
	if err != nil {
		return nil, err
	}

	meta := new(chart.Metadata)
	if err := yaml.Unmarshal([]byte(chartYaml), meta); err != nil {
		return nil, err
	}

	meta.Version = strings.TrimPrefix(version, "v")
	if err := meta.Validate(); err != nil {
		return nil, err
	}

	updatedChart, err := yaml.Marshal(&meta)
	if err != nil {
		return nil, err
	}

	return core.NewFile("Chart.yaml", string(updatedChart)), nil
}

func helmReleaseDryRun(ctx context.Context, source *dagger.Directory) error {
	return helmPublish(ctx, source, "main", nil, "", true)
}

func helmPublish(
	ctx context.Context,
	source *dagger.Directory,
	target string,
	githubToken *dagger.Secret,
	registry string,
	dryRun bool,
) error {
	if registry == "" {
		registry = "ghcr.io/dagger"
	}
	version := strings.TrimPrefix(target, "helm/chart/")
	_, err := helmChart(source).
		With(func(c *dagger.Container) *dagger.Container {
			if githubToken != nil {
				return c.WithSecretVariable("GITHUB_TOKEN", githubToken)
			}
			return c
		}).
		With(func(c *dagger.Container) *dagger.Container {
			if dryRun {
				return c.WithExec([]string{"helm", "package", "."})
			}
			script := strings.Join([]string{
				"set -x",
				"helm registry login " + registry + " --username dagger --password $GITHUB_TOKEN",
				"helm package .",
				"helm push dagger-helm-" + strings.TrimPrefix(version, "v") + ".tgz oci://" + registry,
				"helm registry logout " + registry,
			}, " && \\")
			return c.WithExec([]string{"sh", "-c", script})
		}).
		Sync(ctx)
	return err
}
