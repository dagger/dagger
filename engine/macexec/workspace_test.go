package macexec

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMacWorkspaceDigestIncludesMetadata(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "input")
	require.NoError(t, os.WriteFile(p, []byte("contents"), 0640))
	st, err := os.Stat(p)
	require.NoError(t, err)
	digest := func() string {
		packed, err := PrepareWorkspace(t.Context(), src)
		require.NoError(t, err)
		defer packed.Close()
		return packed.Digest
	}
	original := digest()
	require.Equal(t, original, digest())
	require.NoError(t, os.Chtimes(p, st.ModTime().Add(time.Hour), st.ModTime()))
	require.Equal(t, original, digest())
	mtime := st.ModTime().Add(time.Hour)
	require.NoError(t, os.Chtimes(p, mtime, mtime))
	withTime := digest()
	require.NotEqual(t, original, withTime)
	require.NoError(t, os.Chmod(p, 0600))
	require.NotEqual(t, withTime, digest())
}

func TestMacWorkspaceDigestAcrossIndependentMounts(t *testing.T) {
	digest := func(rootTime time.Time) string {
		root := t.TempDir()
		rel := filepath.Join(root, "parent")
		require.NoError(t, os.Mkdir(rel, 0750))
		file := filepath.Join(rel, "input")
		require.NoError(t, os.WriteFile(file, []byte("same inputs"), 0640))
		require.NoError(t, os.Link(file, filepath.Join(rel, "link")))
		sameTime := time.Unix(1234, 5678)
		require.NoError(t, os.Chtimes(file, sameTime, sameTime))
		require.NoError(t, os.Chtimes(rel, sameTime, sameTime))
		require.NoError(t, os.Chtimes(root, rootTime, rootTime))
		packed, err := PrepareWorkspace(t.Context(), root)
		require.NoError(t, err)
		defer packed.Close()
		return packed.Digest
	}
	require.Equal(t, digest(time.Unix(20, 0)), digest(time.Unix(30, 0)))
}

func TestMacOutputArchiveRejectsOutOfScopeWrites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []tar.Header
		want    string
	}{
		{
			name: "symlink ancestor",
			entries: []tar.Header{
				{Name: "out", Typeflag: tar.TypeSymlink, Linkname: "outside"},
				{Name: "out/evil", Typeflag: tar.TypeReg},
			},
			want: "non-directory ancestor",
		},
		{
			name: "symlink ancestor after descendant",
			entries: []tar.Header{
				{Name: "out/child", Typeflag: tar.TypeReg},
				{Name: "out", Typeflag: tar.TypeSymlink, Linkname: "outside"},
			},
			want: "non-directory ancestor",
		},
		{
			name: "hard link target",
			entries: []tar.Header{
				{Name: "out", Typeflag: tar.TypeLink, Linkname: "../outside"},
			},
			want: "invalid hard-link target",
		},
		{
			name: "out of scope",
			entries: []tar.Header{
				{Name: "outside", Typeflag: tar.TypeReg},
			},
			want: "undeclared Mac output",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, h := range tc.entries {
				require.NoError(t, tw.WriteHeader(&h))
			}
			require.NoError(t, tw.Close())
			entries, outputBytes, err := readWorkspaceOutputs(t.Context(), &buf, int64(buf.Len()), t.TempDir(), []string{"out"})
			require.ErrorContains(t, err, tc.want)
			require.Zero(t, entries)
			require.Zero(t, outputBytes)
		})
	}
}

func TestCapturedWorkspaceMustRestoreBeforeSavingMachine(t *testing.T) {
	output := t.TempDir()
	archive := filepath.Join(output, outputArchive)
	file, err := os.Create(archive)
	require.NoError(t, err)
	w := tar.NewWriter(file)
	require.NoError(t, w.WriteHeader(&tar.Header{
		Name: "tool", Typeflag: tar.TypeReg, Mode: 0755, Format: tar.FormatPAX,
		PAXRecords: map[string]string{workspaceAttributePrefix + "example": "!"},
	}))
	require.NoError(t, w.Close())
	require.NoError(t, file.Close())

	_, _, err = validateWorkspaceOutputs(t.Context(), archive, []string{"."})
	require.NoError(t, err)
	require.ErrorContains(t, verifyCapturedWorkspace(t.Context(), output), "decode Mac extended attribute")
	files, err := os.ReadDir(output)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, outputArchive, files[0].Name())
}

func TestFullMacWorkspaceCapture(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS tar implementation")
	}
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "removed"), []byte("old"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "retained"), []byte("old"), 0600))
	packed, err := PrepareWorkspace(t.Context(), src)
	require.NoError(t, err)
	defer packed.Close()

	key := make([]byte, 16)
	_, err = rand.Read(key)
	require.NoError(t, err)
	root := fmt.Sprintf("/private/tmp/dagger-mac-container-%x/container", key)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(root)) })
	// Use the actual sampler accounting with a deterministic process fixture.
	samples := append(slices.Clone(simulatorScript), []byte(`
package DaggerMacSimulator;
no warnings 'redefine';
my $cpu = 0;
sub sample_processes {
	$cpu += 1000;
	return { 12345678 => { identity => "simulator", service => 1, parent => 0, rss => 4096, cpu => $cpu } };
}
1;
`)...)
	require.NoError(t, os.WriteFile(filepath.Join(packed.dir, "simulator.pl"), samples, 0600))
	marker := filepath.Join(t.TempDir(), "background-process-ran")
	cmd := exec.CommandContext(t.Context(), "/usr/bin/perl", "workspace.pl", "--container-root", root, ".", "", string(actionPrivate), "all",
		"/bin/sh", "-ec", `
			(/bin/sleep 1; /usr/bin/touch "$1") </dev/null >/dev/null 2>&1 &
			rm removed; printf changed > retained; touch new .hidden ../machine-file
		`, "private-test", marker)
	cmd.Dir = packed.dir
	log, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", log)
	usageFile, err := os.ReadFile(filepath.Join(packed.dir, simulatorUsageFile))
	require.NoError(t, err)
	usage := parseSimulatorUsage(string(usageFile))
	require.NotNil(t, usage)
	require.Positive(t, usage.cpuUS)
	require.EqualValues(t, 4096, usage.peakRSS)
	require.Never(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 1100*time.Millisecond, 100*time.Millisecond)

	_, err = os.Lstat(root)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.FileExists(t, filepath.Join(filepath.Dir(root), "machine-file"))

	dst := t.TempDir()
	require.NoError(t, ExtractFullWorkspace(t.Context(), packed.dir, dst))
	files, err := os.ReadDir(dst)
	require.NoError(t, err)
	require.Len(t, files, 3)
	require.Equal(t, ".hidden", files[0].Name())
	require.Equal(t, "new", files[1].Name())
	require.Equal(t, "retained", files[2].Name())
	contents, err := os.ReadFile(filepath.Join(dst, "retained"))
	require.NoError(t, err)
	require.Equal(t, "changed", string(contents))

	cmd = exec.CommandContext(t.Context(), "/usr/bin/perl", "workspace.pl", "--container-root", root, filepath.Dir(root), "", "shared", "0",
		"/bin/sh", "-ec", "test -f machine-file; test -f container/retained")
	cmd.Dir = packed.dir
	log, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", log)
	_, err = os.Lstat(root)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.FileExists(t, filepath.Join(filepath.Dir(root), "machine-file"))
}

func TestSelectedMacWorkspaceCapture(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS tar implementation")
	}
	src := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(src, "src"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "src", "obsolete"), []byte("old"), 0600))
	packed, err := PrepareWorkspace(t.Context(), src)
	require.NoError(t, err)
	defer packed.Close()
	key := make([]byte, 16)
	_, err = rand.Read(key)
	require.NoError(t, err)
	root := fmt.Sprintf("/private/tmp/dagger-mac-container-%x/container", key)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(root)) })

	run := func(outputs, shell string, paths ...string) {
		t.Helper()
		args := []string{"workspace.pl", "--container-root", root, "src", "", string(actionBatch), outputs}
		args = append(args, paths...)
		args = append(args, "/bin/sh", "-ec", shell)
		cmd := exec.CommandContext(t.Context(), "/usr/bin/perl", args...)
		cmd.Dir = packed.dir
		log, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", log)
	}
	run("3", "test ! -e build; mkdir build; echo new > build/tool; rm obsolete; touch ignored", "obsolete", "build/tool", "missing")
	require.NoError(t, WithWorkspaceOutputs(t.Context(), packed.dir, []string{"src/obsolete", "src/build/tool", "src/missing"}, func(root string) error {
		tool, err := os.ReadFile(filepath.Join(root, "src", "build", "tool"))
		require.NoError(t, err)
		require.Equal(t, "new\n", string(tool))
		require.NoFileExists(t, filepath.Join(root, "src", "obsolete"))
		require.NoFileExists(t, filepath.Join(root, "src", "missing"))
		require.NoFileExists(t, filepath.Join(root, "src", "ignored"))
		return nil
	}))
	run("1", "cd ..; rm -rf src", "obsolete")
	require.NoError(t, WithWorkspaceOutputs(t.Context(), packed.dir, []string{"src/obsolete"}, func(root string) error {
		require.NoDirExists(t, filepath.Join(root, "src"))
		return nil
	}))
	require.NoError(t, os.Remove(filepath.Join(packed.dir, outputArchive)))
	run("0", "touch ignored")
	require.NoFileExists(t, filepath.Join(packed.dir, outputArchive))
}

func TestFailedMacWorkspaceIsAvailableToDebugger(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS tar implementation")
	}
	ctx := t.Context()
	packed, err := PrepareWorkspace(ctx, t.TempDir())
	require.NoError(t, err)
	defer packed.Close()
	key := make([]byte, 16)
	_, err = rand.Read(key)
	require.NoError(t, err)
	root := fmt.Sprintf("/private/tmp/dagger-mac-container-%x/container", key)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(root)) })

	cmd := exec.CommandContext(ctx, "/usr/bin/perl", "workspace.pl", "--container-root", root, "--hold-failure", ".", "", string(actionPrivate), "all",
		"/bin/sh", "-ec", `
			printf 'started\n' >> attempts
			printf 'inspect this' > failed-output
			exit 7
		`)
	cmd.Dir = packed.dir
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, 7, exit.ExitCode())
	attempts, err := os.ReadFile(filepath.Join(root, "attempts"))
	require.NoError(t, err)
	require.Equal(t, "started\n", string(attempts))
	output, err := os.ReadFile(filepath.Join(root, "failed-output"))
	require.NoError(t, err)
	require.Equal(t, "inspect this", string(output))
	marker, err := os.ReadFile(filepath.Join(packed.dir, failureMarker))
	require.NoError(t, err)
	require.Equal(t, "7\n", string(marker))
	require.NoFileExists(t, filepath.Join(packed.dir, outputArchive))
}

func TestMacWorkspaceGuestPathPreflight(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("Perl is required to test the worker path preflight")
	}
	script, err := filepath.Abs("workspace.pl")
	require.NoError(t, err)
	for _, names := range [][2]string{
		{"Readme", "README"},
		{"café", "cafe\u0301"},
	} {
		t.Run(names[0], func(t *testing.T) {
			probe := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(probe, names[0]), nil, 0600))
			_, err := os.Lstat(filepath.Join(probe, names[1]))
			aliases := err == nil
			if err != nil {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			workspace := t.TempDir()
			manifest := filepath.Join(t.TempDir(), "input.paths")
			require.NoError(t, os.WriteFile(manifest, []byte("D"+names[0]+"\x00D"+names[1]+"\x00"), 0600))
			cmd := exec.CommandContext(t.Context(), perl, "-e", `require $ARGV[0]; reserve_input_paths(@ARGV[1,2]);`, script, manifest, workspace)
			output, err := cmd.CombinedOutput()
			if aliases {
				require.Error(t, err)
				require.Contains(t, string(output), "Mac input path collision")
			} else {
				require.NoError(t, err, string(output))
				require.DirExists(t, filepath.Join(workspace, names[0]))
				require.DirExists(t, filepath.Join(workspace, names[1]))
			}
		})
	}
}
