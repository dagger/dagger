package mac

import (
	"fmt"
	"strings"

	"golang.org/x/mod/semver"
)

const (
	cuaMacImageRepository        = "ghcr.io/trycua/macos"
	cuaMinimumRuntimeHostVersion = "14.0.0"
)

// CUAImage identifies a public macOS VM image and its guest and host requirements.
type CUAImage struct {
	Reference      string
	Digest         string
	OSVersion      string
	OSBuild        string
	Architecture   string
	XcodeVersion   string
	XcodeBuild     string
	HostOS         string
	MinHostVersion string
	tag            string
}

// MatchesOSVersion accepts the major version or the full release version.
// An empty selector accepts any release.
func (i CUAImage) MatchesOSVersion(selector string) bool {
	major, _, _ := strings.Cut(i.OSVersion, ".")
	return selector == "" || selector == i.OSVersion || selector == major
}

// SupportsHost checks the host requirements of Lume and the image's hardware model.
func (i CUAImage) SupportsHost(os, arch, version string) bool {
	return os == i.HostOS && arch == i.Architecture &&
		supportsCUARuntimeVersion(version) && semver.Compare("v"+version, "v"+i.MinHostVersion) >= 0
}

func supportsCUARuntimeVersion(version string) bool {
	return semver.IsValid("v"+version) && semver.Compare("v"+version, "v"+cuaMinimumRuntimeHostVersion) >= 0
}

// Images in preference order. The minimum host versions come from the
// MinimumSupportedOS field in each image's Lume hardware model.
// The SystemVersion.plist files in the first disk layers identify the guest
// versions and builds. The Cua doctor report also confirms Tahoe's architecture.
var cuaMacImages = [...]CUAImage{
	{
		tag:            "26-20261021-fca2193",
		Digest:         "sha256:7cb23670cad48a6723cf667bc63c444b83dc0c73756c23b614897127d5ba22ba",
		OSVersion:      "26.5.2",
		OSBuild:        "25F84",
		Architecture:   "arm64",
		HostOS:         "darwin",
		MinHostVersion: "13.0.0",
	},
	{
		// Cua copied this image from macos-sequoia-cua:15.3. The disk
		// contains the 15.3.1 update.
		tag:            "15-20260923-d1e98af",
		Digest:         "sha256:92f2a3b60cfb9b3edf91fe3d52356771eaa67c719eee9a35e080c73854562fe9",
		OSVersion:      "15.3.1",
		OSBuild:        "24D70",
		Architecture:   "arm64",
		HostOS:         "darwin",
		MinHostVersion: "13.0.0",
	},
}

// ResolveCUAImage selects an immutable image without contacting Cua or the registry.
func ResolveCUAImage(selector string) (CUAImage, error) {
	return resolveCUAImage(selector, "", "", "", false)
}

// ResolveCUAImageForHost selects an immutable image compatible with a known host.
// With no selector, it prefers an image with the host's macOS major version.
func ResolveCUAImageForHost(selector, os, arch, version string) (CUAImage, error) {
	if selector == "" {
		major, _, _ := strings.Cut(version, ".")
		if image, err := resolveCUAImage(major, os, arch, version, true); err == nil {
			return image, nil
		}
	}
	return resolveCUAImage(selector, os, arch, version, true)
}

func resolveCUAImage(selector, os, arch, version string, checkHost bool) (CUAImage, error) {
	available := make([]string, 0, len(cuaMacImages))
	for _, image := range cuaMacImages {
		if checkHost && !image.SupportsHost(os, arch, version) {
			continue
		}
		if image.MatchesOSVersion(selector) {
			// Lume pulls by tag. Cua takes the digest from the combined reference.
			image.Reference = cuaMacImageRepository + ":" + image.tag + "@" + image.Digest
			return image, nil
		}
		available = append(available, image.OSVersion)
	}
	if len(available) == 0 {
		for _, image := range cuaMacImages {
			available = append(available, image.OSVersion)
		}
		return CUAImage{}, fmt.Errorf("no managed macOS image supports host %s/%s %s (available macOS guest versions %s)", os, arch, version, strings.Join(available, ", "))
	}
	return CUAImage{}, fmt.Errorf("no managed macOS image for macOS %q (available versions %s)", selector, strings.Join(available, ", "))
}
