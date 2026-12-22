package core

import (
	"bytes"
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func TestGitObjectTime(t *testing.T) {
	sha1 := func(prefix string) string { return prefix + "0123456789abcdef0123456789abcdef01" }
	sha256 := func(prefix string) string {
		return prefix + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
	}
	for _, tc := range []struct {
		name, oid string
		want      time.Time
	}{
		{"first possible time", sha1("00000000"), time.Date(1980, time.January, 2, 0, 0, 0, 0, time.UTC)},
		{"one second later", sha1("00000001"), time.Date(1980, time.January, 2, 0, 0, 1, 0, time.UTC)},
		{"one minute later", sha1("0000003c"), time.Date(1980, time.January, 2, 0, 1, 0, 0, time.UTC)},
		{"last possible time", sha1("3fffffff"), time.Date(2014, time.January, 10, 13, 37, 3, 0, time.UTC)},
		// The two high bits of the 32 are dropped: 2^30 is one whole cycle.
		{"first cycle ends", sha1("40000000"), time.Date(1980, time.January, 2, 0, 0, 0, 0, time.UTC)},
		{"top bits dropped", sha1("c0000005"), time.Date(1980, time.January, 2, 0, 0, 5, 0, time.UTC)},
		{"all ones", sha1("ffffffff"), time.Date(2014, time.January, 10, 13, 37, 3, 0, time.UTC)},
		{"upper case", sha1("0000000A"), time.Date(1980, time.January, 2, 0, 0, 10, 0, time.UTC)},
		{"sha256 object ID", sha256("00000007"), time.Date(1980, time.January, 2, 0, 0, 7, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := gitObjectTime(tc.oid)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Zero(t, got.Nanosecond(), "a time is whole seconds")
		})
	}

	// A different object ID in the first 4 bytes gives a different time; one
	// that differs only after them does not.
	a, err := gitObjectTime("12345678aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)
	b, err := gitObjectTime("12345679aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)
	c, err := gitObjectTime("12345678bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	require.Equal(t, a, c)

	for _, bad := range []string{"", "1234567", "not-an-oid-at-all", "1234567g1234567890123456789012345678901"} {
		_, err := gitObjectTime(bad)
		require.Error(t, err, "oid %q", bad)
	}
}

func TestParseGitCheckoutObjects(t *testing.T) {
	const (
		blob   = "1234567890123456789012345678901234567890"
		blob2  = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
		subBlb = "0000000200000000000000000000000000000000"
	)
	// A path may hold anything but NUL, tab included, so it is read whole.
	const weird = "a b\tc\nd\"e\\f"
	entry := func(mode, oid, p string) string { return mode + " " + oid + " 0\t" + p + "\x00" }
	listing := entry("100644", blob, "file") +
		entry("100755", blob2, "dir/run") +
		entry("120000", blob, "link") +
		entry("100644", blob2, weird) +
		entry("160000", blob, "uninitialized-submodule") +
		entry("100644", subBlb, "sub/file")

	objects, err := parseGitCheckoutObjects([]byte(listing))
	require.NoError(t, err)
	require.Equal(t, gitCheckoutObjects{
		"file":     blob,
		"dir/run":  blob2,
		"link":     blob,
		weird:      blob2,
		"sub/file": subBlb,
	}, objects)

	empty, err := parseGitCheckoutObjects(nil)
	require.NoError(t, err)
	require.Empty(t, empty)

	for name, bad := range map[string]string{
		"no tab":         "100644 " + blob + " 0 file\x00",
		"missing fields": "100644 " + blob + "\tfile\x00",
		"short object":   "100644 abc 0\tfile\x00",
		"not hex":        "100644 zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz 0\tfile\x00",
	} {
		_, err := parseGitCheckoutObjects([]byte(bad))
		require.Error(t, err, name)
	}
}

func TestGitCheckoutObjectsTimesOf(t *testing.T) {
	objects := gitCheckoutObjects{"file": "00000009aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	times, err := objects.timesOf("file")
	require.NoError(t, err)
	require.Len(t, times, 2)
	require.Equal(t, gitCheckoutTime.Unix()+9, times[0].Sec)
	require.Equal(t, times[0], times[1], "access and modification times match")

	for _, other := range []string{"dir", ".git/HEAD", "missing"} {
		times, err = objects.timesOf(other)
		require.NoError(t, err)
		require.Equal(t, gitCheckoutTimes(), times, other)
	}
	times, err = gitCheckoutObjects(nil).timesOf("file")
	require.NoError(t, err)
	require.Equal(t, gitCheckoutTimes(), times)
}

// gitTreeObjects lists the object ID of every file and symlink of rev's tree
// in the repository dir, by path below prefix. It reads the commit itself, not
// a checkout's index, so a test can check a checkout against it. A submodule's
// own entry is not listed, as it is no object of the checkout.
func gitTreeObjects(t *testing.T, dir, rev, prefix string) gitCheckoutObjects {
	t.Helper()
	out, err := gitutil.NewEngineGitCLI(gitutil.WithDir(dir)).Run(context.Background(), "ls-tree", "-r", "-z", "--full-tree", rev)
	require.NoError(t, err)
	objects := gitCheckoutObjects{}
	for line := range bytes.SplitSeq(out, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		meta, name, ok := bytes.Cut(line, []byte{'\t'})
		fields := bytes.Fields(meta) // mode, type, object ID
		require.True(t, ok && len(fields) == 3, "unexpected ls-tree entry %q", line)
		if string(fields[0]) != gitModeGitlink {
			objects[path.Join(prefix, string(name))] = string(fields[2])
		}
	}
	return objects
}

// requireGitObjectTimes checks the times of every path below dir, a checkout:
// each file or symlink that objects names has its object ID's time, and
// everything else (directories, .git, a submodule's .git file) the fixed time.
// Every named path must exist.
func requireGitObjectTimes(t *testing.T, dir string, objects gitCheckoutObjects) {
	t.Helper()
	seen := map[string]bool{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		want := gitCheckoutTime
		if oid, ok := objects[rel]; ok {
			seen[rel] = true
			if want, err = gitObjectTime(oid); err != nil {
				return err
			}
		}
		require.Equal(t, want.Unix(), info.ModTime().Unix(), "time of %s", rel)
		return nil
	}))
	for p := range objects {
		require.True(t, seen[p], "%s was not checked out", p)
	}
}
