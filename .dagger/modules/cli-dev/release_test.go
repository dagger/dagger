package main

import (
	"slices"
	"testing"
)

const testCommit = "191f909d25525b9a42c5b0e81b1c7583fe4f4e32"

// Installers and the docs link to these objects, so a release must upload
// exactly them: a tag's under its version, main's under its commit and then as
// the head.
func TestCLIS3UploadSets(t *testing.T) {
	archives := func(dir, label string) []string {
		return []string{
			dir + "/dagger_" + label + "_darwin_amd64.tar.gz",
			dir + "/dagger_" + label + "_darwin_arm64.tar.gz",
			dir + "/dagger_" + label + "_linux_amd64.tar.gz",
			dir + "/dagger_" + label + "_linux_arm64.tar.gz",
			dir + "/dagger_" + label + "_linux_armv7.tar.gz",
			dir + "/dagger_" + label + "_windows_amd64.zip",
			dir + "/dagger_" + label + "_windows_arm64.zip",
			dir + "/checksums.txt",
		}
	}
	for tag, want := range map[string][]string{
		"main": append(
			archives("dagger/main/"+testCommit, testCommit),
			archives("dagger/main/head", "head")...,
		),
		"v1.2.3":        archives("dagger/releases/1.2.3", "v1.2.3"),
		"v1.2.3-beta.4": archives("dagger/releases/1.2.3-beta.4", "v1.2.3-beta.4"),
	} {
		built := []string{"checksums.txt"}
		for _, label := range cliReleaseLabels(tag, testCommit) {
			built = append(built, cliReleaseArchiveNames(label)...)
		}
		var got []string
		for _, set := range cliS3UploadSets(tag, testCommit) {
			for _, file := range set.Files {
				got = append(got, set.Dir+"/"+file)
				if !slices.Contains(built, file) {
					t.Errorf("a release of %s uploads %s, which it doesn't build", tag, file)
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("a release of %s uploads\n%q, want\n%q", tag, got, want)
		}
	}
}

// Every published CLI says which commit it's of. One of main has no engine of
// its version to run on, so it runs its commit's engine; a release's CLI runs
// its version's.
func TestPublishedCLIStamps(t *testing.T) {
	const (
		revision  = "github.com/dagger/dagger/internal/version/buildinfo.InjectedVCSRevision=" + testCommit
		engineTag = "github.com/dagger/dagger/engine.Tag=" + testCommit
	)
	for version, wantTag := range map[string]bool{"": true, "v1.2.3": false} {
		cli, err := New(t.Context(), "", nil, nil, version, testCommit, false)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(cli.Values, revision) {
			t.Errorf("version %q: no commit in %q", version, cli.Values)
		}
		if slices.Contains(cli.Values, engineTag) != wantTag {
			t.Errorf("version %q: pinned to the commit's engine is %v, want %v, in %q", version, !wantTag, wantTag, cli.Values)
		}
	}
}
