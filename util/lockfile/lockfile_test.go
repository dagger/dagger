package lockfile

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var headerLineCount = len(strings.Split(HeaderComment, "\n"))

func TestParseRejectsV1(t *testing.T) {
	input := strings.Join([]string{
		`[["version","1"]]`,
		`["","container.from",["alpine:latest","linux/amd64"],"sha256:3d23f8","float"]`,
	}, "\n")

	_, err := Parse([]byte(input))
	require.ErrorContains(t, err, `unsupported lockfile version "1"`)
	var versionErr *UnsupportedVersionError
	require.ErrorAs(t, err, &versionErr)
	require.False(t, versionErr.IsNewer())
}

func TestParseRejectsFutureVersion(t *testing.T) {
	_, err := Parse([]byte(`[["version","3"]]`))
	require.ErrorContains(t, err, `unsupported lockfile version "3"`)

	var versionErr *UnsupportedVersionError
	require.True(t, errors.As(err, &versionErr))
	require.Equal(t, "3", versionErr.Version)
	require.Equal(t, "2", versionErr.Supported)
	require.True(t, versionErr.IsNewer())
}

func TestParseRejectsMergeConflict(t *testing.T) {
	input := strings.Join([]string{
		`<<<<<<< HEAD`,
		`[["version","2"]]`,
		`["","oci-sha",["alpine:latest"],"old"]`,
		`=======`,
		`[["version","2"]]`,
		`["","oci-sha",["alpine:latest"],"new"]`,
		`>>>>>>> branch`,
	}, "\n")

	_, err := Parse([]byte(input))
	require.ErrorIs(t, err, ErrMergeConflict)
}

func TestMarshalDeterministicOrdering(t *testing.T) {
	lock := New()
	require.NoError(t, lock.Set("b", "lookup", []any{"x"}, "r3"))
	require.NoError(t, lock.Set("", "git.resolveRef", []any{"c", "d"}, "r1"))
	require.NoError(t, lock.Set("", "git.resolveRef", []any{"a", "b"}, "r2"))

	output, err := lock.Marshal()
	require.NoError(t, err)

	require.Equal(t, strings.Join([]string{
		HeaderComment,
		`[["version","2"]]`,
		`["","git.resolveRef",["a","b"],"r2"]`,
		`["","git.resolveRef",["c","d"],"r1"]`,
		`["b","lookup",["x"],"r3"]`,
	}, "\n"), string(output))
}

func TestOptionsAreInlineWithInputsAndCanonical(t *testing.T) {
	lock := New()
	inputs := []any{
		"registry.example/acme/image",
		[]any{"protocol", "https"},
		[]any{"insecureSkipTLSVerify", true},
	}
	require.NoError(t, lock.Set("", "oci-latest", inputs, "2.0.0"))

	output, err := lock.Marshal()
	require.NoError(t, err)
	require.Equal(t, strings.Join([]string{
		HeaderComment,
		`[["version","2"]]`,
		`["","oci-latest",["registry.example/acme/image",["insecureSkipTLSVerify",true],["protocol","https"]],"2.0.0"]`,
	}, "\n"), string(output))

	reparsed, err := Parse(output)
	require.NoError(t, err)
	value, ok := reparsed.Get("", "oci-latest", inputs)
	require.True(t, ok)
	require.Equal(t, "2.0.0", value)
}

func TestInputFormatWithAndWithoutOptions(t *testing.T) {
	lock := New()
	require.NoError(t, lock.Set(
		"",
		"git-latest",
		[]any{"github.com/dagger/sdk-helpers", []any{"version", "v1"}},
		"refs/tags/v1.2.3",
	))
	require.NoError(t, lock.Set(
		"",
		"git-latest",
		[]any{"github.com/dagger/sdk-helpers"},
		"refs/tags/v1.3.0",
	))

	output, err := lock.Marshal()
	require.NoError(t, err)
	require.Contains(t, string(output),
		`["","git-latest",["github.com/dagger/sdk-helpers",["version","v1"]],"refs/tags/v1.2.3"]`,
	)
	require.Contains(t, string(output),
		`["","git-latest",["github.com/dagger/sdk-helpers"],"refs/tags/v1.3.0"]`,
	)
}

func TestParseDuplicateTupleOverwrites(t *testing.T) {
	input := strings.Join([]string{
		`[["version","2"]]`,
		`["","oci-sha",["alpine:latest"],"old"]`,
		`["","oci-sha",["alpine:latest"],"new"]`,
	}, "\n")

	lock, err := Parse([]byte(input))
	require.NoError(t, err)

	value, ok := lock.Get("", "oci-sha", []any{"alpine:latest"})
	require.True(t, ok)
	require.Equal(t, "new", value)

	output, err := lock.Marshal()
	require.NoError(t, err)
	require.Equal(t, headerLineCount+2, len(strings.Split(string(output), "\n")))
	require.Contains(t, string(output), `"new"`)
	require.NotContains(t, string(output), `"old"`)
}

func TestParseMalformedAndEmpty(t *testing.T) {
	t.Run("empty file", func(t *testing.T) {
		lock, err := Parse(nil)
		require.NoError(t, err)

		output, err := lock.Marshal()
		require.NoError(t, err)
		require.Empty(t, output)
	})

	t.Run("missing header", func(t *testing.T) {
		_, err := Parse([]byte(`["","container.from",["alpine:latest"],"abc","float"]`))
		require.Error(t, err)
		require.ErrorContains(t, err, "missing version header")
	})

	t.Run("unsupported version", func(t *testing.T) {
		_, err := Parse([]byte(`[["version","3"]]`))
		require.Error(t, err)
		require.ErrorContains(t, err, "unsupported lockfile version")
	})

	t.Run("invalid tuple length", func(t *testing.T) {
		_, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`["","oci-sha"]`,
		}, "\n")))
		require.Error(t, err)
		require.ErrorContains(t, err, "invalid tuple length")
	})

	t.Run("options after output", func(t *testing.T) {
		_, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`["","oci-sha",["alpine:latest"],"sha256:abc",[["protocol","https"]]]`,
		}, "\n")))
		require.ErrorContains(t, err, "invalid tuple length 5: expected 4")
	})

	t.Run("invalid json", func(t *testing.T) {
		_, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`not-json`,
		}, "\n")))
		require.Error(t, err)
		require.ErrorContains(t, err, "invalid tuple JSON")
	})

	t.Run("unordered object input", func(t *testing.T) {
		_, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`["","git-sha",[{"ref":"main"}],"abc"]`,
		}, "\n")))
		require.Error(t, err)
		require.ErrorContains(t, err, "unordered object/map/dict in lock inputs")
	})

	t.Run("duplicate options", func(t *testing.T) {
		_, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`["","oci-sha",["alpine:latest",["protocol","http"],["protocol","https"]],"sha256:abc"]`,
		}, "\n")))
		require.ErrorContains(t, err, `duplicate option "protocol"`)
	})

	t.Run("non-string value", func(t *testing.T) {
		_, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`["","oci-latest",["alpine"],true]`,
		}, "\n")))
		require.ErrorContains(t, err, "invalid value")
	})

	t.Run("grouped inputs", func(t *testing.T) {
		lock, err := Parse([]byte(strings.Join([]string{
			`[["version","2"]]`,
			`["","git-sha",["repo","main"],"abc"]`,
		}, "\n")))
		require.NoError(t, err)

		data, err := lock.Marshal()
		require.NoError(t, err)
		require.Equal(t, strings.Join([]string{
			HeaderComment,
			`[["version","2"]]`,
			`["","git-sha",["repo","main"],"abc"]`,
		}, "\n"), string(data))
	})
}

func TestSetRejectsUnorderedInputObjects(t *testing.T) {
	lock := New()
	err := lock.Set("", "git.resolveRef", []any{map[string]any{"ref": "main"}}, "abc")
	require.Error(t, err)
	require.ErrorContains(t, err, "unordered object/map/dict in lock inputs")
}

func TestComments(t *testing.T) {
	t.Run("marshal emits header comment before version", func(t *testing.T) {
		lock := New()
		require.NoError(t, lock.Set("", "oci-sha", []any{"alpine:latest"}, "sha256:abc"))
		output, err := lock.Marshal()
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(output), HeaderComment+"\n"+`[["version","2"]]`+"\n"))
		for _, line := range strings.Split(HeaderComment, "\n") {
			require.True(t, strings.HasPrefix(line, "#"), "header line %q is not a comment", line)
		}
	})

	t.Run("comments are ignored anywhere", func(t *testing.T) {
		lock, err := Parse([]byte(strings.Join([]string{
			`# leading comment`,
			`  # indented comment`,
			`[["version","2"]]`,
			`# between entries`,
			`["","oci-sha",["alpine:latest"],"sha256:abc"]`,
			`#["","oci-sha",["busybox:latest"],"sha256:def"]`,
			`# trailing comment`,
		}, "\n")))
		require.NoError(t, err)
		require.Len(t, lock.Entries(), 1)
		value, ok := lock.Get("", "oci-sha", []any{"alpine:latest"})
		require.True(t, ok)
		require.Equal(t, "sha256:abc", value)
		_, ok = lock.Get("", "oci-sha", []any{"busybox:latest"})
		require.False(t, ok)
	})

	t.Run("comment-only file is empty", func(t *testing.T) {
		lock, err := Parse([]byte("# nothing here\n"))
		require.NoError(t, err)
		require.Empty(t, lock.Entries())
		output, err := lock.Marshal()
		require.NoError(t, err)
		require.Empty(t, output)
	})

	t.Run("custom comments are not preserved", func(t *testing.T) {
		lock, err := Parse([]byte(strings.Join([]string{
			`# custom comment`,
			`[["version","2"]]`,
			`["","oci-sha",["alpine:latest"],"sha256:abc"]`,
		}, "\n")))
		require.NoError(t, err)
		output, err := lock.Marshal()
		require.NoError(t, err)
		require.NotContains(t, string(output), "custom comment")
		require.Equal(t, strings.Join([]string{
			HeaderComment,
			`[["version","2"]]`,
			`["","oci-sha",["alpine:latest"],"sha256:abc"]`,
		}, "\n"), string(output))
	})

	t.Run("marshal output round-trips", func(t *testing.T) {
		lock := New()
		require.NoError(t, lock.Set("", "oci-sha", []any{"alpine:latest"}, "sha256:abc"))
		output, err := lock.Marshal()
		require.NoError(t, err)
		reparsed, err := Parse(output)
		require.NoError(t, err)
		again, err := reparsed.Marshal()
		require.NoError(t, err)
		require.Equal(t, string(output), string(again))
	})
}

func TestCloneIsIndependent(t *testing.T) {
	inputs := []any{"alpine:latest", []any{"platform", "linux/amd64"}}
	lock := New()
	require.NoError(t, lock.Set("", "oci-sha", inputs, "original"))

	clone := lock.Clone()
	require.NoError(t, clone.Set("", "oci-sha", inputs, "changed"))
	require.NoError(t, clone.Set("", "oci-sha", []any{"golang:latest"}, "added"))
	value, ok := lock.Get("", "oci-sha", inputs)
	require.True(t, ok)
	require.Equal(t, "original", value)
	require.Len(t, lock.Entries(), 1)

	// The inputs a lockfile returns are the caller's own, nested ones too.
	returned := lock.Clone().Entries()[0].Inputs
	returned[0] = "changed"
	returned[1].([]any)[1] = "changed"
	require.Equal(t, inputs, lock.Entries()[0].Inputs)
}

func TestMarshalWritesInputsCanonically(t *testing.T) {
	lock, err := Parse([]byte(`[["version","2"]]
["", "lookup", ["a<b>&c", 9007199254740993, 1.50, null, ["x"], ["z", true], ["a", "b"]], "value"]`))
	require.NoError(t, err)

	output, err := lock.Marshal()
	require.NoError(t, err)
	lines := strings.Split(string(output), "\n")
	require.Equal(t, `["","lookup",["a\u003cb\u003e\u0026c",9007199254740993,1.50,null,["x"],["a","b"],["z",true]],"value"]`, lines[len(lines)-1])
}
