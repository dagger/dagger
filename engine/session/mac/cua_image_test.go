package mac

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveCUAImage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		selectors                   []string
		tag, version, build, digest string
	}{
		{
			selectors: []string{"", "26", "26.5.2"},
			tag:       "26-20261021-fca2193",
			version:   "26.5.2",
			build:     "25F84",
			digest:    "sha256:7cb23670cad48a6723cf667bc63c444b83dc0c73756c23b614897127d5ba22ba",
		},
		{
			selectors: []string{"15", "15.3.1"},
			tag:       "15-20260923-d1e98af",
			version:   "15.3.1",
			build:     "24D70",
			digest:    "sha256:92f2a3b60cfb9b3edf91fe3d52356771eaa67c719eee9a35e080c73854562fe9",
		},
	} {
		for _, selector := range tc.selectors {
			t.Run(selector, func(t *testing.T) {
				t.Parallel()
				image, err := ResolveCUAImage(selector)
				require.NoError(t, err)
				require.Equal(t, tc.version, image.OSVersion)
				require.Equal(t, tc.build, image.OSBuild)
				require.Equal(t, tc.digest, image.Digest)
				require.Equal(t, "ghcr.io/trycua/macos:"+tc.tag+"@"+tc.digest, image.Reference)
				require.Equal(t, "arm64", image.Architecture)
				require.Empty(t, image.XcodeVersion)
				require.Empty(t, image.XcodeBuild)
			})
		}
	}
}

func TestResolveCUAImageRejectsUnavailableVersions(t *testing.T) {
	t.Parallel()

	for _, selector := range []string{"2", "14", "15.2", "15.3", "26.5", "26.5.3", "latest", "ghcr.io/trycua/macos:26", "26 "} {
		t.Run(selector, func(t *testing.T) {
			t.Parallel()
			image, err := ResolveCUAImage(selector)
			require.ErrorContains(t, err, "available versions 26.5.2, 15.3.1")
			require.Empty(t, image)
		})
	}
}

func TestResolveCUAImageForHost(t *testing.T) {
	t.Parallel()

	image, err := ResolveCUAImageForHost("", "darwin", "arm64", "14.0.0")
	require.NoError(t, err)
	require.Equal(t, "26.5.2", image.OSVersion)
	require.Equal(t, "13.0.0", image.MinHostVersion)
	image, err = ResolveCUAImageForHost("", "darwin", "arm64", "15.7.3")
	require.NoError(t, err)
	require.Equal(t, "15.3.1", image.OSVersion)
	image, err = ResolveCUAImageForHost("26", "darwin", "arm64", "15.7.3")
	require.NoError(t, err)
	require.Equal(t, "26.5.2", image.OSVersion)

	for _, tc := range []struct{ os, arch, version string }{
		{"darwin", "amd64", "15.7.3"},
		{"darwin", "arm64", "13.7.6"},
		{"darwin", "arm64", ""},
		{"linux", "arm64", "15.7.3"},
		{"", "arm64", "15.7.3"},
	} {
		t.Run(tc.os+"/"+tc.arch+"/"+tc.version, func(t *testing.T) {
			t.Parallel()
			image, err := ResolveCUAImageForHost("", tc.os, tc.arch, tc.version)
			require.ErrorContains(t, err, "available macOS guest versions 26.5.2, 15.3.1")
			require.Empty(t, image)
		})
	}
}
