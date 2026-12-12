package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/observer"
)

func TestTreeDigestKeyNamesTheQuestion(t *testing.T) {
	paths := observer.Paths{Looked: []string{"a/b.go", "c"}, Listed: []string{"a"}, Absent: []string{"d"}}
	key := treeDigestKey("snap1", "/src", paths)
	require.Equal(t, key, treeDigestKey("snap1", "/src", observer.Paths{
		Looked: []string{"a/b.go", "c"}, Listed: []string{"a"}, Absent: []string{"d"},
	}), "the same question has the same key")

	for name, other := range map[string]string{
		"another snapshot": treeDigestKey("snap2", "/src", paths),
		"another selector": treeDigestKey("snap1", "/other", paths),
		"a path less":      treeDigestKey("snap1", "/src", observer.Paths{Looked: []string{"a/b.go"}, Listed: []string{"a"}, Absent: []string{"d"}}),
		"another path":     treeDigestKey("snap1", "/src", observer.Paths{Looked: []string{"a/b.go", "e"}, Listed: []string{"a"}, Absent: []string{"d"}}),
		"a path moved to another list": treeDigestKey("snap1", "/src", observer.Paths{
			Looked: []string{"a/b.go", "c"}, Listed: []string{"a", "d"}, Absent: nil,
		}),
		"paths joined":     treeDigestKey("snap1", "/src", observer.Paths{Looked: []string{"a/b.goc"}, Listed: []string{"a"}, Absent: []string{"d"}}),
		"a boundary moved": treeDigestKey("snap1", "/src", observer.Paths{Looked: []string{"a/b.g", "oc"}, Listed: []string{"a"}, Absent: []string{"d"}}),
		"lists shifted": treeDigestKey("snap1", "/src", observer.Paths{
			Looked: []string{"a/b.go"}, Listed: []string{"c", "a"}, Absent: []string{"d"},
		}),
	} {
		require.NotEqual(t, key, other, name)
	}
}

// The memo is bounded by how many answers it keeps, so a key can't grow with
// the selector or the paths it names.
func TestTreeDigestKeyIsTheSameSizeWhateverItNames(t *testing.T) {
	short := treeDigestKey("snap1", "/src", observer.Paths{Looked: []string{"a"}})
	long := treeDigestKey("snap1"+strings.Repeat("i", 1<<10), strings.Repeat("/dir", 1<<10), observer.Paths{
		Looked: []string{strings.Repeat("p", 1<<12), "b"}, Listed: []string{"c"}, Absent: []string{"d"},
	})
	require.Len(t, short, 32)
	require.Len(t, long, len(short))
}

func TestTreeDigestMemoAnswersOnce(t *testing.T) {
	memo := newTreeDigestMemo(8)
	ran := 0
	ask := func(key string, answer digest.Digest) (digest.Digest, bool) {
		held, didRun, err := memo.remembered(key, func() (digest.Digest, error) {
			ran++
			return answer, nil
		})
		require.NoError(t, err)
		return held, didRun
	}

	held, didRun := ask("a", "sha256:1")
	require.True(t, didRun)
	require.Equal(t, digest.Digest("sha256:1"), held)

	// Asked again, it is the first answer, and nothing runs.
	held, didRun = ask("a", "sha256:other")
	require.False(t, didRun)
	require.Equal(t, digest.Digest("sha256:1"), held)
	require.Equal(t, 1, ran)

	held, didRun = ask("b", "sha256:2")
	require.True(t, didRun)
	require.Equal(t, digest.Digest("sha256:2"), held)
	require.Equal(t, 2, ran)
}

func TestTreeDigestMemoKeepsNoFailure(t *testing.T) {
	memo := newTreeDigestMemo(8)
	_, ran, err := memo.remembered("a", func() (digest.Digest, error) { return "", errors.New("unreadable") })
	require.Error(t, err)
	require.True(t, ran)

	held, ran, err := memo.remembered("a", func() (digest.Digest, error) { return "sha256:1", nil })
	require.NoError(t, err)
	require.True(t, ran, "a failed answer is asked again")
	require.Equal(t, digest.Digest("sha256:1"), held)
}

func TestTreeDigestMemoForgetsTheLeastRecentlyAsked(t *testing.T) {
	memo := newTreeDigestMemo(3)
	for i := range 3 {
		memo.put(fmt.Sprint(i), digest.Digest(fmt.Sprint("sha256:", i)))
	}
	// Asking for 0 makes 1 the one asked for longest ago.
	_, ok := memo.get("0")
	require.True(t, ok)
	memo.put("3", "sha256:3")

	_, ok = memo.get("1")
	require.False(t, ok, "the answer asked for longest ago is dropped")
	for _, key := range []string{"0", "2", "3"} {
		_, ok = memo.get(key)
		require.True(t, ok, key)
	}
	require.Equal(t, 3, memo.recent.Len())
	require.Len(t, memo.entries, 3)
}

func TestCountTreeDigests(t *testing.T) {
	ctx, count := CountTreeDigests(context.Background())
	treeDigestCountFrom(ctx).note(true)
	treeDigestCountFrom(ctx).note(false)
	treeDigestCountFrom(ctx).note(false)
	asked, ran := count()
	require.Equal(t, int64(3), asked)
	require.Equal(t, int64(1), ran)

	// A context without a count is left alone.
	treeDigestCountFrom(context.Background()).note(true)
}
