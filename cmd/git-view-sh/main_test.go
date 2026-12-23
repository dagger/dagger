//go:build linux

package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The invocations Git makes to start git-upload-pack give the path, however
// it is quoted.
func TestUploadPackPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		path string
	}{
		{"plain", []string{"sh", "-c", "git-upload-pack '/work/repo'", "git-upload-pack '/work/repo'"}, "/work/repo"},
		{"without the repeated command", []string{"sh", "-c", "git-upload-pack '/work/repo'"}, "/work/repo"},
		{"quote", []string{"sh", "-c", `git-upload-pack '/work/it'\''s'`, `git-upload-pack '/work/it'\''s'`}, "/work/it's"},
		{"bang", []string{"sh", "-c", `git-upload-pack '/work/a'\!'b'`, `git-upload-pack '/work/a'\!'b'`}, "/work/a!b"},
		{"quote at the end", []string{"sh", "-c", `git-upload-pack '/work/a'\'''`}, "/work/a'"},
		{"space", []string{"sh", "-c", "git-upload-pack '/work/a b'"}, "/work/a b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, err := uploadPackPath(tc.argv)
			require.NoError(t, err)
			require.Equal(t, tc.path, path)
		})
	}
}

// Everything else a configuration or a hook can ask a shell to run is refused.
func TestUploadPackPathRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"no command", []string{"sh"}},
		{"script file", []string{"sh", "/hooks/pre-commit"}},
		{"program", []string{"sh", "-c", "touch /marker", "touch /marker"}},
		{"receive-pack", []string{"sh", "-c", "git-receive-pack '/work/repo'"}},
		{"upload-archive", []string{"sh", "-c", "git-upload-archive '/work/repo'"}},
		{"chained", []string{"sh", "-c", "git-upload-pack '/work/repo'; touch /marker"}},
		{"unquoted path", []string{"sh", "-c", "git-upload-pack /work/repo"}},
		{"substitution", []string{"sh", "-c", "git-upload-pack '/work/repo'$(touch /marker)"}},
		{"backslash outside a quote", []string{"sh", "-c", `git-upload-pack '/work/repo'\x'y'`}},
		{"unterminated", []string{"sh", "-c", "git-upload-pack '/work/repo"}},
		{"empty path", []string{"sh", "-c", "git-upload-pack "}},
		{"command and its repeat differ", []string{"sh", "-c", "git-upload-pack '/a'", "git-upload-pack '/b'"}},
		{"extra arguments", []string{"sh", "-c", "git-upload-pack '/a'", "git-upload-pack '/a'", "x"}},
		{"other flag", []string{"sh", "-e", "git-upload-pack '/a'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := uploadPackPath(tc.argv)
			require.Error(t, err)
		})
	}
}
