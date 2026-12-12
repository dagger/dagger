package mac

import (
	"regexp"
	"strings"
	"testing"
)

func TestManagedXcodeReleases(t *testing.T) {
	versions := []string{
		"16.0", "16.1", "16.2", "16.3", "16.4",
		"26.0", "26.0.1", "26.1", "26.1.1", "26.2", "26.3", "26.4", "26.4.1", "26.5", "26.6",
	}
	if len(managedXcodeReleases) != len(versions) {
		t.Fatalf("got %d stable releases, want %d", len(managedXcodeReleases), len(versions))
	}
	buildPattern := regexp.MustCompile(`^[0-9]+[A-Z][0-9]+[a-z]?$`)
	checksumPattern := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			release, ok := managedXcodeReleases[version]
			if !ok {
				t.Fatal("missing stable release")
			}
			if !buildPattern.MatchString(release.build) {
				t.Errorf("invalid build %q", release.build)
			}
			stem := "Xcode_" + strings.TrimSuffix(version, ".0")
			archives := []string{stem + ".xip"}
			if strings.HasPrefix(version, "26.") {
				archives = []string{stem + "_Apple_silicon.xip", stem + "_Universal.xip"}
			}
			if len(release.archives) != len(archives) {
				t.Errorf("got archives %v, want %v", release.archives, archives)
			}
			for _, name := range archives {
				checksum, ok := release.archives[name]
				if !ok {
					t.Errorf("missing stable archive %q", name)
					continue
				}
				if !checksumPattern.MatchString(checksum) {
					t.Errorf("invalid SHA-1 checksum %q for %q", checksum, name)
				}
			}
		})
	}
}
