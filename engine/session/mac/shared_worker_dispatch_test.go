//go:build darwin

package mac

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSharedWorkerBind(t *testing.T) {
	const id = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const workspaceParent = "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef"
	lease := &sharedWorkerLease{
		gate:      &sharedWorkerGate{root: t.TempDir()},
		workspace: workspaceParent + "/container",
		id:        id,
		slot:      "1",
	}
	argv := []string{
		"/usr/bin/sandbox-exec",
		"-D", "WORKSPACE=" + workspaceParent + "/container",
		"-D", "PARENT=" + workspaceParent,
		"-D", "LEASE=/private/tmp/dagger-mac-" + id,
		"-p", "(version 1)", "/bin/true",
	}
	makeRequest := func(marker, workingDirectory, stdout string) []byte {
		var request []byte
		for _, arg := range argv {
			request = sharedAppendField(request, 1, []byte(arg))
		}
		env := sharedAppendField(nil, 1, []byte(SharedWorkerLeaseEnv))
		env = sharedAppendField(env, 2, []byte(marker))
		request = sharedAppendField(request, 2, env)
		request = sharedAppendField(request, 3, []byte(workingDirectory))
		request = sharedAppendField(request, 4, []byte(stdout))
		request = sharedAppendField(request, 5, []byte("42/stderr"))
		request = sharedAppendField(request, 6, []byte("42/root"))
		request = sharedAppendField(request, 7, []byte("42/tmp"))
		return sharedAppendField(request, 8, []byte("42/server_logs"))
	}

	t.Run("bind current lease", func(t *testing.T) {
		bound, dir, err := lease.bind(makeRequest(id, "", "42/stdout"))
		if err != nil {
			t.Fatal(err)
		}
		wantDir := filepath.Join(lease.gate.root, "1", "build", "42")
		if dir != wantDir {
			t.Fatalf("action directory = %q, want %q", dir, wantDir)
		}
		actual, err := sharedStrings(bound, 1)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]string{argv[0], "-D", "ACTION_BUILD=" + dir}, argv[1:]...)
		if !reflect.DeepEqual(actual, want) {
			t.Fatalf("arguments = %q, want %q", actual, want)
		}
	})

	for _, tc := range []struct {
		name, marker, cwd, stdout string
		code                      codes.Code
	}{
		{"previous lease", strings.Repeat("A", len(id)), "", "42/stdout", codes.PermissionDenied},
		{"invalid output path", id, "", "../stdout", codes.InvalidArgument},
		{"invalid working directory", id, "../other", "42/stdout", codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := lease.bind(makeRequest(tc.marker, tc.cwd, tc.stdout)); status.Code(err) != tc.code {
				t.Fatalf("bind returned %v, want %s", err, tc.code)
			}
		})
	}
	t.Run("duplicate lease marker", func(t *testing.T) {
		b := makeRequest(id, "", "42/stdout")
		entries, err := sharedBytesField(b, 2)
		if err != nil {
			t.Fatal(err)
		}
		b = sharedAppendField(b, 2, entries[0])
		if _, _, err := lease.bind(b); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("bind returned %v, want permission denied", err)
		}
	})
}
