package schema

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// secretReplayName is the name of the secret that every session of these
// tests sets, so that the handle is one on both engines: it derives from the
// name and the module scope, not from the plaintext or the client.
const secretReplayName = "replay-secret"

type secretHeadArgs struct {
	Secret core.SecretID
}

// secretReplayEngine is a transfer engine with Query.secretHead, a Directory
// whose call reads its secret argument's plaintext and makes its own
// snapshot, as a Git checkout made with a token does. It records the
// plaintext each of its runs read.
type secretReplayEngine struct {
	*transferTestEngine
	mu   sync.Mutex
	read []string
}

func newSecretReplayEngine(t *testing.T, salt []byte) *secretReplayEngine {
	t.Helper()
	e := &secretReplayEngine{transferTestEngine: newTransferTestEngine(t, salt)}
	dagql.Fields[*core.Query]{
		dagql.Func("secretHead", func(ctx context.Context, _ *core.Query, args secretHeadArgs) (*core.Directory, error) {
			secret, err := args.Secret.Load(ctx, e.dag)
			if err != nil {
				return nil, err
			}
			plaintext, err := secret.Self().Plaintext(ctx)
			if err != nil {
				return nil, err
			}
			e.mu.Lock()
			e.read = append(e.read, string(plaintext))
			e.mu.Unlock()
			ref, _ := e.store.Build(t, nil, "data", "made here\n")
			dir := &core.Directory{Platform: core.Platform{OS: "linux", Architecture: "amd64"}, Dir: new(core.LazyAccessor[string, *core.Directory]), Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory])}
			dir.SetPath("/")
			dir.SetSnapshot(ref)
			return dir, nil
		}).IsPersistable().FollowsFromInputs(),
	}.Install(e.dag)
	return e
}

// session is a new session of the engine, whose context holds the engine's
// server, as the context of a client's call does: the replay of a call needs
// it.
func (e *secretReplayEngine) session(t *testing.T, name string) context.Context {
	t.Helper()
	return dagql.ContextWithServer(e.transferTestEngine.session(t, name), e.dag)
}

// plaintexts is the plaintext each run of secretHead read, in order.
func (e *secretReplayEngine) plaintexts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.read...)
}

// setSecret is the real setSecret field, selected in the session of ctx.
func (e *secretReplayEngine) setSecret(t *testing.T, ctx context.Context, plaintext string) dagql.ObjectResult[*core.Secret] {
	t.Helper()
	var secret dagql.ObjectResult[*core.Secret]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &secret, dagql.Selector{Field: "setSecret", Args: []dagql.NamedInput{
		{Name: "name", Value: dagql.NewString(secretReplayName)},
		{Name: "plaintext", Value: dagql.NewString(plaintext)},
	}}))
	return secret
}

// secretHead is secretHead(secret:), whose dependency on the secret's row is
// made through the call's argument.
func (e *secretReplayEngine) secretHead(t *testing.T, ctx context.Context, secret dagql.ObjectResult[*core.Secret]) dagql.ObjectResult[*core.Directory] {
	t.Helper()
	secretID, err := secret.ID()
	require.NoError(t, err)
	var head dagql.ObjectResult[*core.Directory]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &head, dagql.Selector{Field: "secretHead", Args: []dagql.NamedInput{
		{Name: "secret", Value: dagql.NewID[*core.Secret](secretID)},
	}}))
	return head
}

// secretReplayOnB is engine B after engine A's session set the secret, made
// secretHead of it, and sent it to B, which merged it.
type secretReplayOnB struct {
	a, b *secretReplayEngine
	// handle is the secret's session resource handle.
	handle dagql.SessionResourceHandle
	// head is the row of the merged secretHead on B.
	head uint64
}

// withSecretReplayOnB runs check with B once A's session a1 has set the
// secret to the plaintext real-a, made secretHead of it, and sent it, with no
// content, to B.
func withSecretReplayOnB(t *testing.T, check func(*secretReplayOnB)) {
	t.Helper()
	salt := transferTestSalt(t)
	a, b := newSecretReplayEngine(t, salt), newSecretReplayEngine(t, salt)
	actx := a.session(t, "a1")
	secret := a.setSecret(t, actx, "real-a")
	head := a.secretHead(t, actx, secret)
	require.Equal(t, []string{"real-a"}, a.plaintexts(), "A's call read the plaintext its session set")

	reply, err := b.cache.MergeValues(b.session(t, "merge"), dagql.CloudCacheID, protocoltest.Download(a.export(t, actx, head)))
	require.NoError(t, err)
	require.Len(t, reply.Imported(), 1, "the head lands on B")
	check(&secretReplayOnB{a: a, b: b, handle: secret.Self().Handle, head: reply.Imported()[0].ResultID})
}

// A session that holds the secret, reading a merged result that depends on
// it, gets it without setSecret running again: the replay of the result's call
// finds the session's own row for the secret's frame, and the call reads the
// plaintext the session set. A setSecret run by the replay would have run with
// the frame's masked plaintext, and bound it as the client's.
func TestReplayKeepsThePlaintextOfASessionThatHoldsTheSecret(t *testing.T) {
	t.Parallel()
	for _, reached := range []string{"by-lookup", "by-result-id"} {
		t.Run(reached, func(t *testing.T) {
			t.Parallel()
			withSecretReplayOnB(t, func(s *secretReplayOnB) {
				b1 := s.b.session(t, "b1")
				own := s.b.setSecret(t, b1, "real-b")
				require.Equal(t, s.handle, own.Self().Handle, "the sessions of both engines hold one handle")

				var head dagql.ObjectResult[*core.Directory]
				switch reached {
				case "by-lookup":
					head = s.b.secretHead(t, b1, own)
					id, err := s.b.cache.PersistedResultID(head)
					require.NoError(t, err)
					require.Equal(t, s.head, id, "the call over the session's own secret hits the merged row")
				case "by-result-id":
					loaded, err := s.b.cache.LoadResultByResultID(b1, "b1-session", s.b.dag, s.head)
					require.NoError(t, err)
					head = loaded.(dagql.ObjectResult[*core.Directory])
				}
				require.Empty(t, s.b.plaintexts(), "the merged row has no content, and nothing has run on B")

				// The content is demanded, and B runs the call as an engine
				// without the record does, through a replay of the recorded
				// recipe, which holds the secret's frame.
				require.Equal(t, []string{"data"}, demandedDirectoryEntries(t, b1, head))
				require.Equal(t, []string{"real-b"}, s.b.plaintexts(), "the call ran once, and read the plaintext of the session that holds the secret")

				plaintext, err := own.Self().Plaintext(b1)
				require.NoError(t, err)
				require.Equal(t, "real-b", string(plaintext), "the plaintext bound to the client is still the one it set")
				bound, err := s.b.cache.ResolveSessionResourceCandidates(b1, "b1-session", "b1-client", s.handle)
				require.NoError(t, err)
				require.Len(t, bound, 1, "the client's session holds the handle once")
			})
		})
	}
}

// A session that never set the secret is refused a merged result that depends
// on the secret's row through a call's argument, so it never reaches a replay
// of the call. The refusal binds nothing to the session, and a session that
// holds the secret is served the same row.
func TestSessionWithoutTheSecretIsRefusedAMergedResultThatDependsOnIt(t *testing.T) {
	t.Parallel()
	withSecretReplayOnB(t, func(s *secretReplayOnB) {
		b1 := s.b.session(t, "b1")
		s.b.setSecret(t, b1, "real-b")
		_, err := s.b.cache.LoadResultByResultID(b1, "b1-session", s.b.dag, s.head)
		require.NoError(t, err, "a session that holds the secret is served the merged result")

		b2 := s.b.session(t, "b2")
		_, err = s.b.cache.LoadResultByResultID(b2, "b2-session", s.b.dag, s.head)
		require.ErrorContains(t, err, "has not bound the session resources")
		_, err = s.b.cache.ResolveSessionResource(b2, "b2-session", "b2-client", s.handle)
		require.Error(t, err, "the refusal bound nothing to the session")
		require.Empty(t, s.b.plaintexts(), "nothing ran on B")
	})
}
