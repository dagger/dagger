package mac

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/emptypb"
)

func TestLiveManagedActionState(t *testing.T) {
	if os.Getenv("DAGGER_TEST_LIVE_ACTION_STATE") != "1" {
		t.Skip("requires a cached managed Sequoia image and a free VM slot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	dir := t.TempDir()
	newTestProvider := func() *Provider {
		p := newProvider(ctx, "localhost", filepath.Join(dir, "missing.toml"), false, dir)
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	p := newTestProvider()
	requirements := &Requirements{PrivateMachine: true, MacosVersion: "15.3.1"}
	env, err := p.Resolve(ctx, requirements)
	if err != nil || !env.CaptureMachine {
		t.Fatalf("resolve managed Mac: %v (%v)", err, env)
	}
	g, err := p.allocateMachine(ctx, env.Id, "", nil, true, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.release(context.Background()) })
	if err := g.configureActionRoot(ctx, true); err != nil {
		t.Fatal(err)
	}
	uid, err := g.run(ctx, "/usr/bin/sudo -n -- /usr/bin/id -u", nil)
	if err != nil || strings.TrimSpace(uid) != "0" {
		t.Fatalf("run authorized private root action: %q: %v", uid, err)
	}
	if err := g.revokeActionRoot(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.run(ctx, "printf captured > \"$HOME/combined-action-state-marker\"", nil); err != nil {
		t.Fatal(err)
	}
	saved, err := captureCuaActionState(ctx, g, env.Id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = g.cuaAllocation.api.conn.Invoke(cleanup, cuaSandboxRPC+"DeleteCheckpoint", &CuaRPCSandboxRequest{Name: saved.Id}, &emptypb.Empty{})
		catalog, err := openActionStateCatalog("cua")
		if err == nil {
			_ = os.RemoveAll(filepath.Join(string(catalog), saved.Id))
			_ = os.Remove(catalog.path(saved.Id))
		}
	})
	if err := g.release(ctx); err != nil {
		t.Fatal(err)
	}

	p = newTestProvider()
	env, err = p.Resolve(ctx, requirements)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := p.allocateMachine(ctx, env.Id, saved.Id, nil, true, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fork.release(context.Background()) })
	if err := fork.configureActionRoot(ctx, false); err != nil {
		t.Fatal(err)
	}
	got, err := fork.run(ctx, "cat \"$HOME/combined-action-state-marker\"", nil)
	if err != nil || strings.TrimSpace(got) != "captured" {
		t.Fatalf("read saved marker after restore: %q: %v", got, err)
	}
	if err := fork.release(ctx); err != nil {
		t.Fatal(err)
	}
}
