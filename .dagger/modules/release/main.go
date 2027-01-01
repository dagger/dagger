package main

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"
	"text/template"
	"time"

	"dagger/release/internal/dagger"
	"dagger/release/internal/dagger/clients/changie"
	clidev "dagger/release/internal/dagger/clients/cli-dev"
	docsdev "dagger/release/internal/dagger/clients/docs-dev"
	elixirclientdev "dagger/release/internal/dagger/clients/elixir-client-dev"
	enginedev "dagger/release/internal/dagger/clients/engine-dev"
	goclientdev "dagger/release/internal/dagger/clients/go-client-dev"
	javaclientdev "dagger/release/internal/dagger/clients/java-client-dev"
	"dagger/release/internal/dagger/clients/notify"
	phpclientdev "dagger/release/internal/dagger/clients/php-client-dev"
	pythonclientdev "dagger/release/internal/dagger/clients/python-client-dev"
	rubyclientdev "dagger/release/internal/dagger/clients/ruby-client-dev"
	rustclientdev "dagger/release/internal/dagger/clients/rust-client-dev"
	typescriptclientdev "dagger/release/internal/dagger/clients/typescript-client-dev"

	"dagger.io/dagger/core"
	sprig "github.com/go-task/slim-sprig/v3"
	"golang.org/x/mod/semver"
	"golang.org/x/sync/errgroup"
)

// A module that encodes the official release process of the Dagger Engine
//
// It holds no files: every field of the module is part of the identity of every
// check of it, so each function takes what it reads as an argument of its own.
type Release struct{}

type ReleaseReport struct {
	Ref     string
	Commit  string
	Version string

	Date string

	Artifacts []*ReleaseReportArtifact
	FollowUps []*ReleaseReportFollowUp

	Errors []*dagger.Error
}

type ReleaseReportArtifact struct {
	Name string
	Tag  string
	Link string

	Errors []*dagger.Error

	Notify bool   // +private
	Note   string // +private
}

type ReleaseReportFollowUp struct {
	Name string
	Link string
}

//go:embed report.md.tmpl
var reportTmpl string

func (report *ReleaseReport) Markdown(ctx context.Context) (string, error) {
	tmpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(reportTmpl)
	if err != nil {
		return "", err
	}

	var result bytes.Buffer
	err = tmpl.ExecuteTemplate(&result, "", struct {
		*ReleaseReport
		Context context.Context
	}{report, ctx})
	if err != nil {
		return "", err
	}
	return result.String(), nil
}

func (report *ReleaseReport) notify(
	ctx context.Context,
	discordWebhook *dagger.Secret,
) error {
	for _, artifact := range report.Artifacts {
		if !artifact.Notify {
			continue
		}

		message := fmt.Sprintf("%s: https://github.com/dagger/dagger/releases/tag/%s", artifact.Name, artifact.Tag)
		_, err := notify.New().Discord(ctx, discordWebhook, message)
		if err != nil {
			return err
		}
	}

	return nil
}

func (report *ReleaseReport) hasErrors() bool {
	if len(report.Errors) > 0 {
		return true
	}
	for _, artifact := range report.Artifacts {
		if len(artifact.Errors) > 0 {
			return true
		}
	}
	return false
}

// +cache="session"
func (r *Release) Publish( //nolint:gocyclo
	ctx context.Context,
	// What the release is published from, besides the engine's and the CLI's
	// sources: the SDKs, the changelogs, the Helm chart and the Git history
	ws *dagger.Workspace,
	tag string,
	commit string,

	dryRun bool, // +optional

	registryImage string, // +optional
	registryUsername string, // +optional
	registryPassword *dagger.Secret, // +optional

	githubToken *dagger.Secret, // +optional
	githubOrgName string, // +optional
	githubHost string, // +optional
	githubCaCert *dagger.File, // +optional

	netlifyToken *dagger.Secret, // +optional
	netlifyAPIURL string, // +optional
	pypiToken *dagger.Secret, // +optional
	pypiClientsCoreToken *dagger.Secret, // +optional
	pypiRepo string, // +optional
	pypiURL string, // +optional
	npmToken *dagger.Secret, // +optional
	npmRegistryURL string, // +optional
	hexAPIKey *dagger.Secret, // +optional
	hexAPIURL string, // +optional
	cargoRegistryToken *dagger.Secret, // +optional
	cargoRegistryIndex string, // +optional
	goSdkDestRemote string, // +optional
	phpSdkDestRemote string, // +optional
	phpClientsCoreDestRemote string, // +optional
	mavenCentralToken *dagger.Secret, // +optional
	mavenSigningKey *dagger.Secret, // +optional
	mavenSigningPassphrase *dagger.Secret, // +optional
	mavenCentralURL string, // +optional
	mavenRepositoryURL string, // +optional
	mavenSnapshotsURL string, // +optional
	rubygemsAPIKey *dagger.Secret, // +optional
	rubygemsURL string, // +optional

	awsAccessKeyID *dagger.Secret, // +optional
	awsSecretAccessKey *dagger.Secret, // +optional
	awsRegion string, // +optional
	awsBucket string, // +optional
	awsCloudfrontDistribution string, // +optional
	awsEndpointURL string, // +optional
	artefactsFQDN string, // +optional

	helmRegistry string, // +optional

	discordWebhook *dagger.Secret, // +optional
) (*ReleaseReport, error) {
	version := ""
	if semver.IsValid(tag) {
		version = tag
	}

	report := ReleaseReport{
		Date:    time.Now().UTC().Format(time.RFC822),
		Ref:     tag,
		Commit:  commit,
		Version: version,
	}

	artifact := &ReleaseReportArtifact{
		Name:   "🚙 Engine",
		Tag:    tag,
		Notify: true,
	}

	tags := []string{tag, commit}
	if semver.IsValid(version) && semver.Prerelease(version) == "" {
		// this is a public release
		tags = append(tags, "latest")
	}

	cliDevOpts := clidev.CLIDevOpts{
		VCSCommit: commit,
	}
	if version != "" {
		cliDevOpts.Version = version
	}
	cliDev := clidev.New(cliDevOpts)
	// buildEarly builds what a later step of the release uploads, beside a step
	// that leaves it time. That step reuses the build, waits for it if it still
	// runs, and reports the error of one that failed. Nothing of a publish may go
	// on after it returned, so it waits for them all.
	var earlyBuilds sync.WaitGroup
	defer earlyBuilds.Wait()
	buildEarly := func(dir *dagger.Directory) {
		if !dryRun {
			earlyBuilds.Go(func() { _, _ = dir.Sync(ctx) })
		}
	}

	// A dry run of the CLI's publish uploads nothing, so the CLI still goes out
	// only after the engine.
	buildEarly(cliDev.Publish(tag, commit, githubOrgName, clidev.CLIDevPublishOpts{DryRun: true}))
	err := enginedev.New(ws, enginedev.EngineDevOpts{VCSCommit: commit}).Publish(ctx, tags, enginedev.EngineDevPublishOpts{
		Image:            registryImage,
		RegistryUsername: registryUsername,
		RegistryPassword: registryPassword,
		DryRun:           dryRun,
	})
	if err != nil {
		artifact.Errors = append(artifact.Errors, core.NewError(err.Error()))
	}
	report.Artifacts = append(report.Artifacts, artifact)
	engineArtifact := artifact

	artifact = &ReleaseReportArtifact{
		Name: "🚗 CLI",
		Tag:  tag,
	}
	switch {
	case !dryRun && len(engineArtifact.Errors) > 0:
		// The CLI pulls the engine image matching its version on first use,
		// so never publish a CLI whose engine image didn't make it out.
		artifact.Errors = append(artifact.Errors, core.NewError("skipped: the engine publish failed"))
	case !dryRun:
		// The CLI's uploads take little CPU.
		if semver.IsValid(version) {
			number := strings.TrimPrefix(version, "v")
			buildEarly(pythonclientdev.New().Libraries(ws, number))
			buildEarly(phpclientdev.New().Libraries(ws, number))
			buildEarly(javaclientdev.New(ws).Libraries(number))
			buildEarly(rubyclientdev.New(ws).Libraries(number))
		}
		_, err := cliDev.
			Publish(tag, commit, githubOrgName, clidev.CLIDevPublishOpts{
				GitHubToken:        githubToken,
				GitHubHost:         githubHost,
				GitHubCaCert:       githubCaCert,
				AwsAccessKeyID:     awsAccessKeyID,
				AwsSecretAccessKey: awsSecretAccessKey,
				AwsRegion:          awsRegion,
				AwsBucket:          awsBucket,
				ArtefactsFqdn:      artefactsFQDN,
				AwsEndpointURL:     awsEndpointURL,
			}).
			Sync(ctx)
		if err != nil {
			artifact.Errors = append(artifact.Errors, core.NewError(err.Error()))
		}
		err = cliDev.PublishMetadata(ctx, awsAccessKeyID, awsSecretAccessKey, awsRegion, awsBucket, awsCloudfrontDistribution, clidev.CLIDevPublishMetadataOpts{
			AwsEndpointURL: awsEndpointURL,
		})
		if err != nil {
			artifact.Errors = append(artifact.Errors, core.NewError(err.Error()))
		}
	default:
		checkErr, err := cliDev.ReleaseDryRun().Error(ctx)
		if err != nil {
			checkErr = core.NewError(err.Error())
		}
		if checkErr != nil {
			artifact.Errors = append(artifact.Errors, checkErr)
		}
	}
	report.Artifacts = append(report.Artifacts, artifact)

	if report.hasErrors() {
		// early-exit if engine / cli could not Publish
		return &report, nil
	}

	isPrerelease := semver.IsValid(version) && semver.Prerelease(version) != ""
	// Prereleases publish SDK artifacts, but skip stable release promotion,
	// release notes, docs, follow-ups, and notifications.

	if semver.IsValid(version) && !isPrerelease {
		artifact = &ReleaseReportArtifact{
			Name: "📖 Docs",
			Link: "https://docs.dagger.io",
		}
		if !dryRun {
			if err := docsdev.New().Publish(ctx, netlifyToken, docsdev.DocsDevPublishOpts{
				APIURL: netlifyAPIURL,
			}); err != nil {
				artifact.Errors = append(artifact.Errors, core.NewError(err.Error()))
			}
		}
		report.Artifacts = append(report.Artifacts, artifact)
	}

	// The Go SDK releases from release's own repository. Publish runs on the
	// engine .github/actions/call pins, and an engine without "core: give a
	// module served from a module's tree its contextual git" resolves its
	// default source repository, in a module release serves from its tree, to
	// a checkout without the remote's branches and tags. Drop this once the
	// pinned engine includes that change.
	sdkSourceRepo := ws.Git().Head().AsRepository()
	javaLink := "https://central.sonatype.com/artifact/io.dagger/dagger-clients-core/" + strings.TrimPrefix(version, "v")
	if version == "" {
		javaLink = "https://central.sonatype.com/repository/maven-snapshots/io/dagger/dagger-clients-core/maven-metadata.xml"
	}
	// A tagged release stops waiting once the Central Portal has validated the
	// Java libraries, so the report says they may not be listed yet.
	javaNote := ""
	if version != "" {
		javaNote = "validated by the Central Portal, Maven Central may list it later"
	}
	components := []struct {
		name string
		path string
		tag  string
		link string
		dev  bool
		// note is what the report says after release succeeds.
		note    string
		release func(context.Context) error
		dryRun  func(context.Context) error
		// published reports whether the registry already has everything
		// this component uploads for this version.
		published func(context.Context) (bool, error)
	}{
		{
			name: "🐹 Go SDK",
			path: "sdk/go/",
			tag:  "sdk/go/",
			link: "https://pkg.go.dev/dagger.io/dagger@" + cmp.Or(version, "main"),
			dev:  true,
			release: func(ctx context.Context) error {
				return goclientdev.New().Release(ctx, tag, goclientdev.GoClientDevReleaseOpts{
					SourceRepo:  sdkSourceRepo,
					GitHubToken: githubToken,
					DestRemote:  goSdkDestRemote,
				})
			},
			dryRun: func(ctx context.Context) error {
				return goclientdev.New().ReleaseDryRun(ctx, goclientdev.GoClientDevReleaseDryRunOpts{
					SourceRepo: sdkSourceRepo,
					SourceTag:  tag,
					DestRemote: goSdkDestRemote,
				})
			},
		},
		{
			name: "🐍 Python SDK",
			path: "sdk/python/",
			tag:  "sdk/python/",
			link: "https://pypi.org/project/dagger-io/" + strings.TrimPrefix(version, "v"),
			release: func(ctx context.Context) error {
				return pythonclientdev.New().Release(ctx, ws, tag, pythonclientdev.PythonClientDevReleaseOpts{
					PypiRepo:             pypiRepo,
					PypiURL:              pypiURL,
					PypiToken:            pypiToken,
					PypiClientsCoreToken: pypiClientsCoreToken,
				})
			},
			dryRun: func(ctx context.Context) error {
				return checkError(ctx, pythonclientdev.New().Engine(ws).ReleaseDryRun())
			},
			published: func(ctx context.Context) (bool, error) {
				for _, project := range []string{"dagger-io", "dagger-clients-core"} {
					u, err := pypiVersionURL(pypiRepo, pypiURL, project, strings.TrimPrefix(version, "v"))
					if err != nil {
						return false, err
					}
					ok, err := pypiHasFiles(ctx, u, pypiFiles(project, strings.TrimPrefix(version, "v")))
					if !ok || err != nil {
						return false, err
					}
				}
				return true, nil
			},
		},
		{
			name: "⬢ TypeScript SDK",
			path: "sdk/typescript/",
			tag:  "sdk/typescript/",
			link: "https://www.npmjs.com/package/@dagger.io/core/v/" + strings.TrimPrefix(version, "v"),
			release: func(ctx context.Context) error {
				npmVersion := strings.TrimPrefix(version, "v")
				ts := typescriptclientdev.New()
				// Publish only what is not already there. npm refuses a second
				// publish of a version, so a release re-run to repair the
				// dist-tag below must not attempt one.
				already, err := registryHasVersion(ctx, npmVersionURL(npmRegistryURL, npmVersion))
				if err != nil {
					return err
				}
				if !already {
					if err := ts.ReleaseCore(ctx, tag, typescriptclientdev.TypescriptClientDevReleaseCoreOpts{
						NpmToken:       npmToken,
						NpmRegistryURL: npmRegistryURL,
					}); err != nil {
						return err
					}
				}
				currentLatest, err := npmLatestTag(ctx, npmPackumentURL(npmRegistryURL))
				if err != nil {
					return err
				}
				if !shouldMoveNpmLatest(npmVersion, currentLatest) {
					return nil
				}
				return ts.PromoteCoreLatest(ctx, npmVersion, npmToken, typescriptclientdev.TypescriptClientDevPromoteCoreLatestOpts{
					NpmRegistryURL: npmRegistryURL,
				})
			},
			dryRun: func(ctx context.Context) error {
				return checkError(ctx, typescriptclientdev.New().CorePackage(ws).ReleaseDryRun())
			},
			published: func(ctx context.Context) (bool, error) {
				npmVersion := strings.TrimPrefix(version, "v")
				onRegistry, err := registryHasVersion(ctx, npmVersionURL(npmRegistryURL, npmVersion))
				if err != nil || !onRegistry {
					return false, err
				}
				// Not done until `latest` is settled: a release whose publish
				// landed and whose dist-tag move did not has to be retried,
				// and reporting it published is what skipped the repair.
				currentLatest, err := npmLatestTag(ctx, npmPackumentURL(npmRegistryURL))
				if err != nil {
					return false, err
				}
				return !shouldMoveNpmLatest(npmVersion, currentLatest), nil
			},
		},
		{
			name: "🧪 Elixir SDK",
			path: "sdk/elixir/",
			tag:  "sdk/elixir/",
			link: "https://hex.pm/packages/dagger/" + strings.TrimPrefix(version, "v"),
			release: func(ctx context.Context) error {
				return elixirclientdev.New().Publish(ctx, tag, elixirclientdev.ElixirClientDevPublishOpts{
					HexAPIKey: hexAPIKey,
					HexAPIURL: hexAPIURL,
				})
			},
			dryRun: func(ctx context.Context) error {
				return checkError(ctx, elixirclientdev.New().ReleaseDryRun())
			},
			published: func(ctx context.Context) (bool, error) {
				return hexHasReleaseWithDocs(ctx, hexVersionURL(hexAPIURL, strings.TrimPrefix(version, "v")))
			},
		},
		{
			name: "⚙️ Rust SDK",
			path: "sdk/rust/",
			tag:  "sdk/rust/",
			link: "https://crates.io/crates/dagger-sdk/" + strings.TrimPrefix(version, "v"),
			release: func(ctx context.Context) error {
				return rustclientdev.New(ws).
					Release(ctx, tag, cargoRegistryToken, rustclientdev.RustClientDevReleaseOpts{
						CargoRegistryIndex: cargoRegistryIndex,
					})
			},
			dryRun: func(ctx context.Context) error {
				return checkError(ctx, rustclientdev.New(ws).ReleaseDryRun())
			},
			published: func(ctx context.Context) (bool, error) {
				return crateHasVersion(ctx, cargoRegistryIndex, strings.TrimPrefix(version, "v"))
			},
		},
		{
			name: "🐘 PHP SDK",
			path: "sdk/php/",
			tag:  "sdk/php/",
			link: "https://packagist.org/packages/dagger/dagger#" + cmp.Or(version, "dev-main"),
			dev:  true,
			release: func(ctx context.Context) error {
				return phpclientdev.New().Release(ctx, ws, tag, phpclientdev.PhpClientDevReleaseOpts{
					GitHubToken:     githubToken,
					Dest:            phpSdkDestRemote,
					ClientsCoreDest: phpClientsCoreDestRemote,
				})
			},
			dryRun: func(ctx context.Context) error {
				return phpclientdev.New().ReleaseDryRun(ctx, ws)
			},
		},
		{
			name: "☕ Java SDK",
			path: "sdk/java/",
			link: javaLink,
			dev:  true,
			note: javaNote,
			release: func(ctx context.Context) error {
				if version == "" {
					if mavenCentralToken == nil {
						return errors.New("the Java SDK snapshot needs --maven-central-token")
					}
					target, err := targetVersion(ctx, ws.Directory("/", dagger.WorkspaceDirectoryOpts{Include: []string{versionFile}}))
					if err != nil {
						return err
					}
					return javaclientdev.New(ws).Snapshot(ctx, target, mavenCentralToken, javaclientdev.JavaClientDevSnapshotOpts{
						URL: mavenSnapshotsURL,
					})
				}
				if mavenCentralToken == nil || mavenSigningKey == nil || mavenSigningPassphrase == nil {
					return errors.New("the Java SDK needs --maven-central-token, --maven-signing-key and --maven-signing-passphrase")
				}
				return javaclientdev.New(ws).Release(ctx, tag, mavenCentralToken, mavenSigningKey, mavenSigningPassphrase, javaclientdev.JavaClientDevReleaseOpts{
					URL: mavenCentralURL,
				})
			},
			dryRun: func(ctx context.Context) error {
				return checkError(ctx, javaclientdev.New(ws).Engine(ws).ReleaseDryRun())
			},
			published: func(ctx context.Context) (bool, error) {
				if version == "" {
					return false, nil
				}
				for _, artifact := range []string{"dagger-java-sdk", "dagger-clients-core", "dagger-java-annotation-processor", "dagger-clojure"} {
					ok, err := registryHasVersion(ctx, mavenPomURL(mavenRepositoryURL, artifact, strings.TrimPrefix(version, "v")))
					if !ok || err != nil {
						return false, err
					}
				}
				return true, nil
			},
		},
		{
			name: "💎 Ruby SDK",
			link: "https://rubygems.org/gems/dagger-sdk/versions/" + strings.ReplaceAll(strings.TrimPrefix(version, "v"), "-", "."),
			release: func(ctx context.Context) error {
				if rubygemsAPIKey == nil {
					return errors.New("the Ruby SDK needs --rubygems-api-key")
				}
				return rubyclientdev.New(ws).Release(ctx, tag, rubygemsAPIKey, rubyclientdev.RubyClientDevReleaseOpts{
					URL: rubygemsURL,
				})
			},
			dryRun: func(ctx context.Context) error {
				return checkError(ctx, rubyclientdev.New(ws).ReleaseDryRun())
			},
			published: func(ctx context.Context) (bool, error) {
				for _, gem := range []string{"dagger-sdk", "dagger-clients-core"} {
					ok, err := registryHasVersion(ctx, rubygemsVersionURL(rubygemsURL, gem, version))
					if !ok || err != nil {
						return false, err
					}
				}
				return true, nil
			},
		},
		{
			name: "☸️ Helm Chart",
			path: "helm/dagger/",
			tag:  "helm/chart/",
			link: "https://github.com/dagger/dagger/pkgs/container/dagger-helm",
			// Helm publishing was inlined from helm-dev so release owns the
			// package/push step without reintroducing that module dependency.
			release: func(ctx context.Context) error {
				return helmPublish(ctx, helmChartSource(ws), tag, githubToken, helmRegistry, false)
			},
			dryRun: func(ctx context.Context) error {
				return helmReleaseDryRun(ctx, helmChartSource(ws))
			},
		},
	}
	artifacts := make([]*ReleaseReportArtifact, len(components))
	var eg errgroup.Group
	for i, component := range components {
		if component.dev || semver.IsValid(version) {
			// FIXME: use parallel
			eg.Go(func() error {
				// A component without a tag has no changelog here, and no
				// GitHub release.
				target := ""
				if component.tag != "" && semver.IsValid(version) && !isPrerelease {
					target = strings.TrimSuffix(component.tag, "/") + "/" + version
				}

				artifact := &ReleaseReportArtifact{
					Name:   component.name,
					Tag:    target,
					Link:   component.link,
					Notify: target != "",
				}
				artifacts[i] = artifact

				// FIXME: cleanup & simplify
				func() (rerr error) {
					defer func() {
						if rerr != nil {
							artifact.Notify = false
							artifact.Errors = append(artifact.Errors, core.NewError(rerr.Error()))
						}
					}()
					if dryRun {
						if component.dryRun != nil {
							if err := component.dryRun(ctx); err != nil {
								return err
							}
						}
					} else {
						if treatAlreadyPublishedAsDone && component.published != nil {
							// If the lookup itself fails, upload as usual: a
							// duplicate upload then fails the way it always did.
							if published, err := component.published(ctx); err != nil {
								fmt.Printf("could not check whether %s %s is already published, uploading: %v\n", component.name, version, err)
							} else if published {
								artifact.Note = alreadyPublishedNote
								return nil
							}
						}
						if component.release != nil {
							if err := component.release(ctx); err != nil {
								return err
							}
							artifact.Note = component.note
						}
					}
					return nil
				}()

				if target != "" {
					notes := changie.New(ws).LookupEntry(component.path, version)
					repo := "https://github.com/dagger/dagger"
					if githubHost != "" {
						repo = "https://" + githubHost + "/dagger/dagger"
					}
					if err := r.githubRelease(ctx, repo, commit, target, notes, githubToken, githubHost, githubCaCert, dryRun); err != nil {
						artifact.Errors = append(artifact.Errors, core.NewError(err.Error()))
						return nil
					}
				}

				return nil
			})
		}
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	for _, artifact := range artifacts {
		if artifact == nil {
			continue
		}
		report.Artifacts = append(report.Artifacts, artifact)
	}

	if semver.IsValid(version) {
		report.FollowUps = append(report.FollowUps, &ReleaseReportFollowUp{
			Name: "❄️ Nix",
			Link: "https://github.com/dagger/nix",
		})

		report.FollowUps = append(report.FollowUps, &ReleaseReportFollowUp{
			Name: "🍺 Homebrew Tap",
			Link: "https://github.com/dagger/homebrew-tap",
		})
		report.FollowUps = append(report.FollowUps, &ReleaseReportFollowUp{
			Name: "🪟 Winget pkgs",
			Link: "https://github.com/microsoft/winget-pkgs/pulls?q=is%3Apr+in%3Atitle+dagger+" + strings.TrimPrefix(version, "v"),
		})
	}

	if semver.IsValid(version) && !isPrerelease {
		report.FollowUps = append(report.FollowUps, &ReleaseReportFollowUp{
			Name: "🍺 Homebrew Core",
			Link: "https://github.com/Homebrew/homebrew-core/pulls?q=is%3Apr+in%3Atitle+dagger+" + strings.TrimPrefix(version, "v"),
		})

		report.FollowUps = append(report.FollowUps, &ReleaseReportFollowUp{
			Name: "🌌 Daggerverse",
			Link: "https://github.com/dagger/dagger.io/pulls?q=author%3Adagger-ci+is%3Apr+in%3Atitle+dgvs+" + strings.TrimPrefix(version, "v"),
		})
	}

	if semver.IsValid(version) && !isPrerelease && discordWebhook != nil {
		if err := report.notify(ctx, discordWebhook); err != nil {
			report.Errors = append(report.Errors, core.NewError(err.Error()))
		}
	}

	return &report, nil
}

// checkError runs a dependency's check and returns its failure as an error.
func checkError(ctx context.Context, check *core.Check) error {
	checkErr, err := check.Error(ctx)
	if err != nil || checkErr == nil {
		return err
	}
	msg, err := checkErr.Message(ctx)
	if err != nil {
		return err
	}
	return errors.New(msg)
}

// +cache="session"
func (r Release) Notify(
	ctx context.Context,
	// GitHub repository URL
	repository string,
	// The target tag for the release
	// e.g. sdk/typescript/v0.14.0
	target string,
	// Name of the component to release
	name string,
	// Discord webhook
	// +optional
	discordWebhook *dagger.Secret,

	// Whether to perform a dry run without creating the release
	// +optional
	dryRun bool,
) error {
	githubRepo, err := githubRepo(repository, "")
	if err != nil {
		return err
	}
	if dryRun {
		return nil
	}

	if discordWebhook != nil {
		message := fmt.Sprintf("%s: https://github.com/%s/releases/tag/%s", name, githubRepo, target)
		_, err = notify.New().Discord(ctx, discordWebhook, message)
		if err != nil {
			return err
		}
	}

	return nil
}
