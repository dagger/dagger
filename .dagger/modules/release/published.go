package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"dagger/release/internal/dagger/clients/wolfi"
)

// When a package registry already has everything a release is about to
// upload for a component, count that component as published instead of
// uploading it again. Registries reject re-uploads, so without this,
// rerunning a release that failed partway fails again on every component an
// earlier attempt already published. A component that is only partly there
// (a missing wheel or sdist, a Hex package without docs) is uploaded as
// usual, so the registry finishes it or the release fails loudly. Set to
// false to report fully published components as failed instead.
const treatAlreadyPublishedAsDone = true

const alreadyPublishedNote = "already published, not uploaded again"

// pypiVersionURL returns the PyPI JSON API URL for a version of project.
func pypiVersionURL(pypiRepo, pypiURL, project, version string) (string, error) {
	base := "https://pypi.org"
	switch {
	case pypiURL != "":
		u, err := url.Parse(pypiURL)
		if err != nil {
			return "", err
		}
		base = u.Scheme + "://" + u.Host
	case pypiRepo == "test":
		base = "https://test.pypi.org"
	}
	return base + "/pypi/" + project + "/" + pep440Version(version) + "/json", nil
}

var pep440PrereleaseRe = regexp.MustCompile(`^(\d+\.\d+\.\d+)-(alpha|beta|rc)\.?(\d+)$`)

// pep440Version converts a semver prerelease like 1.0.0-beta.17 to the
// normalized form Python packaging publishes it as, 1.0.0b17.
func pep440Version(version string) string {
	m := pep440PrereleaseRe.FindStringSubmatch(version)
	if m == nil {
		return version
	}
	return m[1] + map[string]string{"alpha": "a", "beta": "b", "rc": "rc"}[m[2]] + m[3]
}

// npmVersionURL returns the registry URL for an @dagger.io/core version.
func npmVersionURL(npmRegistryURL, version string) string {
	base := strings.TrimSuffix(npmRegistryURL, "/")
	if base == "" {
		base = "https://registry.npmjs.org"
	}
	return base + "/@dagger.io%2fcore/" + version
}

// hexVersionURL returns the Hex API URL for a dagger package version.
func hexVersionURL(hexAPIURL, version string) string {
	base := strings.TrimSuffix(hexAPIURL, "/")
	if base == "" {
		base = "https://hex.pm/api"
	}
	return base + "/packages/dagger/releases/" + version
}

// registryHasVersion reports whether a registry API URL answers 200 (the
// version exists) or 404 (it doesn't). Any other answer is an error.
func registryHasVersion(ctx context.Context, versionURL string) (bool, error) {
	status, _, err := registryGet(ctx, versionURL)
	if err != nil {
		return false, err
	}
	switch status {
	case "200":
		return true, nil
	case "404":
		return false, nil
	}
	return false, fmt.Errorf("GET %s: unexpected status %s", versionURL, status)
}

// npmLatestTag returns the registry's current `latest` for a package, or "" when
// the package has none yet.
//
// Read from the packument rather than the version document: dist-tags live on
// the package, and a release has to know what `latest` points at now to decide
// whether its own version should replace it.
func npmLatestTag(ctx context.Context, packumentURL string) (string, error) {
	status, body, err := registryGet(ctx, packumentURL)
	if err != nil {
		return "", err
	}
	switch status {
	case "404":
		return "", nil
	case "200":
	default:
		return "", fmt.Errorf("GET %s: unexpected status %s", packumentURL, status)
	}
	var doc struct {
		DistTags map[string]string `json:"dist-tags"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return "", fmt.Errorf("GET %s: decode packument: %w", packumentURL, err)
	}
	return doc.DistTags["latest"], nil
}

// npmPackumentURL returns the registry URL for the @dagger.io/core packument.
func npmPackumentURL(npmRegistryURL string) string {
	base := strings.TrimSuffix(npmRegistryURL, "/")
	if base == "" {
		base = "https://registry.npmjs.org"
	}
	return base + "/@dagger.io%2fcore"
}

// Maven Central lists a version some minutes after the Central Portal
// publishes it.
func mavenPomURL(repositoryURL, artifact, version string) string {
	base := strings.TrimSuffix(repositoryURL, "/")
	if base == "" {
		base = "https://repo1.maven.org/maven2"
	}
	return base + "/io/dagger/" + artifact + "/" + version + "/" + artifact + "-" + version + ".pom"
}

// RubyGems publishes v1.0.0-beta.1 as 1.0.0.beta.1: a "-" would become ".pre.".
func rubygemsVersionURL(rubygemsURL, gem, version string) string {
	base := strings.TrimSuffix(rubygemsURL, "/")
	if base == "" {
		base = "https://rubygems.org"
	}
	return base + "/api/v2/rubygems/" + gem + "/versions/" + strings.ReplaceAll(strings.TrimPrefix(version, "v"), "-", ".") + ".json"
}

// pypiHasFiles reports whether the PyPI JSON API at versionURL lists every
// one of files for that version.
func pypiHasFiles(ctx context.Context, versionURL string, files []string) (bool, error) {
	status, body, err := registryGet(ctx, versionURL)
	if err != nil {
		return false, err
	}
	switch status {
	case "404":
		return false, nil
	case "200":
	default:
		return false, fmt.Errorf("GET %s: unexpected status %s", versionURL, status)
	}
	var release struct {
		URLs []struct {
			Filename string `json:"filename"`
		} `json:"urls"`
	}
	if err := json.Unmarshal([]byte(body), &release); err != nil {
		return false, fmt.Errorf("GET %s: %w", versionURL, err)
	}
	have := map[string]bool{}
	for _, u := range release.URLs {
		have[u.Filename] = true
	}
	for _, f := range files {
		if !have[f] {
			return false, nil
		}
	}
	return true, nil
}

// pypiFiles returns the files a release of project uploads to PyPI.
func pypiFiles(project, version string) []string {
	name := strings.ReplaceAll(project, "-", "_") + "-" + pep440Version(version)
	return []string{name + ".tar.gz", name + "-py3-none-any.whl"}
}

// hexHasReleaseWithDocs reports whether the Hex API at versionURL has the
// release and its docs.
func hexHasReleaseWithDocs(ctx context.Context, versionURL string) (bool, error) {
	status, body, err := registryGet(ctx, versionURL)
	if err != nil {
		return false, err
	}
	switch status {
	case "404":
		return false, nil
	case "200":
	default:
		return false, fmt.Errorf("GET %s: unexpected status %s", versionURL, status)
	}
	var release struct {
		HasDocs bool `json:"has_docs"`
	}
	if err := json.Unmarshal([]byte(body), &release); err != nil {
		return false, fmt.Errorf("GET %s: %w", versionURL, err)
	}
	return release.HasDocs, nil
}

// crateHasVersion reports whether the dagger-sdk crate's entry in a sparse
// Cargo index lists version.
func crateHasVersion(ctx context.Context, cargoRegistryIndex, version string) (bool, error) {
	index := strings.TrimPrefix(cargoRegistryIndex, "sparse+")
	if index == "" {
		index = "https://index.crates.io/"
	}
	entryURL := strings.TrimSuffix(index, "/") + "/da/gg/dagger-sdk"
	status, body, err := registryGet(ctx, entryURL)
	if err != nil {
		return false, err
	}
	switch status {
	case "404":
		return false, nil
	case "200":
	default:
		return false, fmt.Errorf("GET %s: unexpected status %s", entryURL, status)
	}
	for _, line := range strings.Split(body, "\n") {
		var entry struct {
			Vers string `json:"vers"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Vers == version {
			return true, nil
		}
	}
	return false, nil
}

// registryGet fetches url and returns the HTTP status and body.
func registryGet(ctx context.Context, rawURL string) (status, body string, rerr error) {
	out, err := wolfi.New().
		Container(wolfi.WolfiContainerOpts{Packages: []string{"curl", "ca-certificates"}}).
		WithEnvVariable("REGISTRY_URL", rawURL).
		// Ask the registry every time; never reuse an earlier answer.
		WithEnvVariable("CACHE_BUSTER", time.Now().Format(time.RFC3339Nano)).
		WithExec([]string{"sh", "-c", `curl -sS -o /tmp/body -w '%{http_code}' "$REGISTRY_URL" > /tmp/status && cat /tmp/status && echo && cat /tmp/body`}).
		Stdout(ctx)
	if err != nil {
		return "", "", fmt.Errorf("GET %s: %w", rawURL, err)
	}
	status, body, _ = strings.Cut(out, "\n")
	return strings.TrimSpace(status), body, nil
}
