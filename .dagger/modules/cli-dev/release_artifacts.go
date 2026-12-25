package main

import (
	"context"
	"fmt"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/util/parallel"
	"golang.org/x/mod/semver"

	"dagger/cli-dev/internal/dagger"
	"dagger/cli-dev/internal/dagger/clients/alpine"
)

type cliReleaseMode string

const (
	cliReleaseModeMain       cliReleaseMode = "main"
	cliReleaseModeStable     cliReleaseMode = "stable"
	cliReleaseModePrerelease cliReleaseMode = "prerelease"
)

type cliReleaseTarget struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Binary   string `json:"binary"`
	Windows  bool   `json:"windows"`
}

var cliReleaseTargets = []cliReleaseTarget{
	{ID: "darwin_amd64", Platform: "darwin/amd64", Binary: "dagger"},
	{ID: "darwin_arm64", Platform: "darwin/arm64", Binary: "dagger"},
	{ID: "linux_amd64", Platform: "linux/amd64", Binary: "dagger"},
	{ID: "linux_arm64", Platform: "linux/arm64", Binary: "dagger"},
	{ID: "linux_armv7", Platform: "linux/arm/v7", Binary: "dagger"},
	{ID: "windows_amd64", Platform: "windows/amd64", Binary: "dagger.exe", Windows: true},
	{ID: "windows_arm64", Platform: "windows/arm64", Binary: "dagger.exe", Windows: true},
}

func cliReleaseModeForTag(tag string) cliReleaseMode {
	if !semver.IsValid(tag) {
		return cliReleaseModeMain
	}
	if semver.Prerelease(tag) != "" {
		return cliReleaseModePrerelease
	}
	return cliReleaseModeStable
}

func cliReleaseLabels(tag, commit string) []string {
	if cliReleaseModeForTag(tag) == cliReleaseModeMain {
		return []string{commit, "head"}
	}
	return []string{tag}
}

func cliReleaseArchiveNames(label string) []string {
	names := make([]string, 0, len(cliReleaseTargets))
	for _, target := range cliReleaseTargets {
		names = append(names, cliReleaseArchiveName(label, target))
	}
	return names
}

func cliReleaseArchiveName(label string, target cliReleaseTarget) string {
	ext := ".tar.gz"
	if target.Windows {
		ext = ".zip"
	}
	return "dagger_" + label + "_" + target.ID + ext
}

func (cli *CliDev) releaseBinary(target cliReleaseTarget) *dagger.File {
	return cli.Binary(dagger.Platform(target.Platform))
}

func (cli *CliDev) releaseBinaries() *dagger.Directory {
	dir := core.NewDirectory()
	for _, target := range cliReleaseTargets {
		dir = dir.WithFile(
			target.ID+"/"+target.Binary,
			cli.releaseBinary(target),
		)
	}
	return dir
}

// buildReleaseBinaries builds the CLI for every release target, two targets at
// a time. Each build already compiles many packages at once, and a release
// builds the CLI while the engine images build, so building every target at
// once takes a lot of memory.
func (cli *CliDev) buildReleaseBinaries(ctx context.Context) error {
	jobs := parallel.New().WithLimit(2)
	for _, target := range cliReleaseTargets {
		jobs = jobs.WithJob("build CLI for "+target.Platform, func(ctx context.Context) error {
			_, err := cli.releaseBinary(target).Sync(ctx)
			return err
		})
	}
	return jobs.Run(ctx)
}

func (cli *CliDev) releaseDist(ctx context.Context, tag, commit string) (*dagger.Directory, error) {
	if commit == "" {
		return nil, fmt.Errorf("commit must be set")
	}
	// Making the archives would build all the targets at once.
	if err := cli.buildReleaseBinaries(ctx); err != nil {
		return nil, err
	}

	dist := core.NewDirectory()
	for _, label := range cliReleaseLabels(tag, commit) {
		for _, target := range cliReleaseTargets {
			name := cliReleaseArchiveName(label, target)
			dist = dist.WithFile(name, cli.releaseArchive(label, target))
		}
	}

	return dist.WithFile("checksums.txt", cli.releaseChecksums(dist)), nil
}

func (cli *CliDev) releaseArchive(label string, target cliReleaseTarget) *dagger.File {
	name := cliReleaseArchiveName(label, target)
	input := core.NewDirectory().
		WithFile("LICENSE", cli.Source.File("LICENSE"), dagger.DirectoryWithFileOpts{
			Permissions: 0o644,
		}).
		WithFile(target.Binary, cli.releaseBinary(target), dagger.DirectoryWithFileOpts{
			Permissions: 0o755,
		})

	ctr := releaseArchiveBase().
		WithDirectory("/input", input).
		WithExec([]string{"mkdir", "-p", "/out"})
	if target.Windows {
		return ctr.
			WithWorkdir("/input").
			WithExec([]string{"touch", "-t", "198001010000", "LICENSE", target.Binary}).
			WithExec([]string{"zip", "-X", "-q", "/out/" + name, "LICENSE", target.Binary}).
			File("/out/" + name)
	}

	return ctr.
		WithExec([]string{"tar", "--sort=name", "--mtime=UTC 1970-01-01", "--owner=0", "--group=0", "--numeric-owner", "-czf", "/out/" + name, "-C", "/input", "LICENSE", target.Binary}).
		File("/out/" + name)
}

func (cli *CliDev) releaseChecksums(dist *dagger.Directory) *dagger.File {
	return alpine.
		New(alpine.AlpineOpts{
			Branch: "3.22",
		}).
		Container().
		WithDirectory("/dist", dist).
		WithExec([]string{"sh", "-ec", `mkdir -p /out
cd /dist
for file in $(ls | sort); do
	sha256sum "$file"
done > /out/checksums.txt`}).
		File("/out/checksums.txt")
}

func releaseArchiveBase() *dagger.Container {
	return alpine.
		New(alpine.AlpineOpts{
			Branch:   "3.22",
			Packages: []string{"tar", "gzip", "zip"},
		}).
		Container()
}

// Platforms for which we publish the CLI.
func (cli *CliDev) ReleasePlatforms() []string {
	platforms := make([]string, 0, len(cliReleaseTargets))
	for _, target := range cliReleaseTargets {
		platforms = append(platforms, target.Platform)
	}
	return platforms
}

// Package one CLI binary and its license in the release archive format.
func (cli *CliDev) Archive(platform dagger.Platform) (*dagger.File, error) {
	for _, target := range cliReleaseTargets {
		if target.Platform == string(platform) {
			return cli.releaseArchive("dev", target), nil
		}
	}
	return nil, fmt.Errorf("no CLI release archive for %q", platform)
}
