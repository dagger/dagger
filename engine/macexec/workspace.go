package macexec

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/pkg/xattr"
	"go.opentelemetry.io/otel/attribute"
)

//go:embed workspace.pl
var workspaceScript []byte

//go:embed simulator.pl
var simulatorScript []byte

const (
	outputArchive      = "outputs.tar"
	simulatorUsageFile = "simulator-usage"
)

// WorkspaceInput is a prepared workspace and its content identity. The data is
// on disk so an action can upload a large workspace with bounded memory.
type WorkspaceInput struct {
	Digest string
	dir    string
}

func (w *WorkspaceInput) Close() error { return os.RemoveAll(w.dir) }

// WriteArchive sends the prepared workspace files over a non-REAPI transport.
func (w *WorkspaceInput) WriteArchive(dst io.Writer) error {
	archive := tar.NewWriter(dst)
	return errors.Join(archive.AddFS(os.DirFS(w.dir)), archive.Close())
}

func PrepareWorkspace(ctx context.Context, src string) (_ *WorkspaceInput, rerr error) {
	ctx, span := startMacSpan(ctx, "Pack Mac workspace")
	defer endMacSpan(span, &rerr)
	dir, err := os.MkdirTemp("", "dagger-mac-workspace-")
	if err != nil {
		return nil, err
	}
	w := &WorkspaceInput{dir: dir}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, w.Close())
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, "workspace.pl"), workspaceScript, 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "simulator.pl"), simulatorScript, 0600); err != nil {
		return nil, err
	}
	f, err := os.Create(filepath.Join(dir, "input.tar"))
	if err != nil {
		return nil, err
	}
	manifest, err := os.Create(filepath.Join(dir, "input.paths"))
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	paths := bufio.NewWriter(manifest)
	hash := sha256.New()
	// Change the version if engine-side extraction semantics change.
	hash.Write([]byte("dagger-mac-workspace-v1\x00"))
	scriptHash := sha256.Sum256(workspaceScript)
	hash.Write(scriptHash[:])
	simulatorHash := sha256.Sum256(simulatorScript)
	hash.Write(simulatorHash[:])
	archive := bufio.NewWriterSize(io.MultiWriter(f, hash), 128*1024)
	entries, payloadBytes, err := writeWorkspace(ctx, src, archive, paths)
	if err := errors.Join(err, archive.Flush(), paths.Flush(), manifest.Close(), f.Close()); err != nil {
		return nil, err
	}
	info, err := os.Stat(f.Name())
	if err != nil {
		return nil, err
	}
	span.SetAttributes(
		attribute.Int("dagger.io/mac.input.entries", entries),
		attribute.Int64("dagger.io/mac.input.payload.bytes", payloadBytes),
		attribute.Int64("dagger.io/mac.input.archive.bytes", info.Size()),
	)
	w.Digest = fmt.Sprintf("sha256:%x", hash.Sum(nil))
	return w, nil
}

// WriteInputArchive writes a canonical tar archive of the files under root.
func WriteInputArchive(ctx context.Context, root string, dst io.Writer) error {
	_, _, err := writeWorkspace(ctx, root, dst, io.Discard)
	return err
}

func writeWorkspace(ctx context.Context, root string, dst, paths io.Writer) (int, int64, error) {
	tw := tar.NewWriter(dst)
	links := make(map[fileIdentity]string)
	copyBuffer := make([]byte, 32*1024)
	var entries int
	var bytes int64
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var link string
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err = os.Readlink(name)
			if err != nil {
				return err
			}
		case info.IsDir(), info.Mode().IsRegular():
		default:
			return fmt.Errorf("unsupported Mac workspace file type at %q", rel)
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Format = tar.FormatPAX
		h.Name = rel
		if info.IsDir() {
			h.Name += "/"
		}
		h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
		h.Mode &= 01777
		h.ChangeTime, h.AccessTime = time.Time{}, time.Time{}
		if rel == "." {
			// The managed root is synthesized by the Engine. Its mount time is
			// not metadata supplied by the user.
			h.ModTime = time.Unix(0, 0)
		}
		if h.Typeflag == tar.TypeReg {
			if id, ok := hardlinkIdentity(info); ok {
				if first, exists := links[id]; exists {
					h.Typeflag, h.Linkname, h.Size = tar.TypeLink, first, 0
				} else {
					links[id] = rel
				}
			}
		}
		h.PAXRecords, err = workspaceAttributes(name)
		if err != nil {
			return err
		}
		if rel != "." {
			kind := byte('F')
			if h.Typeflag == tar.TypeDir {
				kind = 'D'
			}
			if _, err := fmt.Fprintf(paths, "%c%s\x00", kind, rel); err != nil {
				return err
			}
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		entries++
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		n, err := io.CopyBuffer(tw, workspaceReader{ctx, f}, copyBuffer)
		bytes += n
		return errors.Join(err, f.Close())
	})
	return entries, bytes, errors.Join(err, tw.Close())
}

type workspaceReader struct {
	ctx context.Context
	r   io.Reader
}

func (r workspaceReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Mac and Linux expose different xattr namespaces. Carry ordinary user
// attributes and portable Apple resource metadata, excluding filesystem
// control attributes and protected Apple security metadata.
func safeWorkspaceAttribute(name string) bool {
	if name == "" || len(name) > 250 || strings.ContainsAny(name, "\x00\n=") ||
		strings.HasPrefix(name, "overlay.") || strings.HasPrefix(name, "fuseoverlayfs.") ||
		strings.HasPrefix(name, "containers.") || strings.HasPrefix(name, "containerd.") {
		return false
	}
	return !strings.HasPrefix(name, "com.apple.") || name == "com.apple.FinderInfo" ||
		name == "com.apple.ResourceFork" || strings.HasPrefix(name, "com.apple.metadata:")
}

const workspaceAttributePrefix = "LIBARCHIVE.xattr."

func workspaceAttributes(name string) (map[string]string, error) {
	keys, err := xattr.LList(name)
	if attributeUnsupported(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var attrs map[string]string
	for _, key := range keys {
		attr := key
		if runtime.GOOS == "linux" {
			var ok bool
			attr, ok = strings.CutPrefix(key, "user.")
			if !ok {
				continue
			}
		}
		if !safeWorkspaceAttribute(attr) {
			continue
		}
		value, err := xattr.LGet(name, key)
		if err != nil {
			return nil, err
		}
		if attrs == nil {
			attrs = make(map[string]string)
		}
		attrs[workspaceAttributePrefix+url.PathEscape(attr)] = base64.RawStdEncoding.EncodeToString(value)
	}
	return attrs, nil
}

func restoreWorkspaceAttributes(name string, records map[string]string) error {
	for key, value := range records {
		encoded, ok := strings.CutPrefix(key, workspaceAttributePrefix)
		if !ok {
			continue
		}
		attr, err := url.PathUnescape(encoded)
		if err != nil || !safeWorkspaceAttribute(attr) {
			continue
		}
		data, err := base64.RawStdEncoding.DecodeString(value)
		if err != nil {
			return fmt.Errorf("decode Mac extended attribute %q: %w", attr, err)
		}
		if runtime.GOOS == "linux" {
			attr = "user." + attr
		}
		if err := xattr.LSet(name, attr, data); err != nil && !attributeUnsupported(err) {
			return err
		}
	}
	return nil
}

type directoryMetadata struct {
	name   string
	header *tar.Header
}

// WithWorkspaceOutputs reads the native archive from the immutable action
// snapshot, then makes the declared paths available in a private staging
// directory. The archive remains authoritative when an OCI snapshot transfer
// would otherwise reduce the precision of filesystem metadata.
func WithWorkspaceOutputs(ctx context.Context, root string, outputs []string, apply func(string) error) (rerr error) {
	archive, size, err := openOutputArchive(filepath.Join(root, outputArchive))
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, archive.Close()) }()
	dest, err := os.MkdirTemp("", "dagger-mac-outputs-")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, os.RemoveAll(dest)) }()
	if err := unpackWorkspaceOutputs(ctx, archive, size, dest, outputs); err != nil {
		return err
	}
	return apply(dest)
}

func verifyCapturedWorkspace(ctx context.Context, output string) (rerr error) {
	dest, err := os.MkdirTemp(output, ".verify-workspace-")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, os.RemoveAll(dest)) }()
	return ExtractFullWorkspace(ctx, output, dest)
}

// ExtractFullWorkspace materializes all files in a validated workspace archive.
// The destination must be a new, empty snapshot.
func ExtractFullWorkspace(ctx context.Context, root, dest string) (rerr error) {
	archive, size, err := openOutputArchive(filepath.Join(root, outputArchive))
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, archive.Close()) }()
	return unpackWorkspaceOutputs(ctx, archive, size, dest, []string{"."})
}

func unpackWorkspaceOutputs(ctx context.Context, archive io.Reader, size int64, dest string, outputs []string) (rerr error) {
	ctx, span := startMacSpan(ctx, "Unpack Mac outputs")
	defer endMacSpan(span, &rerr)
	entries, bytes, err := readWorkspaceOutputs(ctx, archive, size, dest, outputs)
	span.SetAttributes(
		attribute.Int("dagger.io/mac.output.entries", entries),
		attribute.Int64("dagger.io/mac.output.bytes", bytes),
		attribute.Int64("dagger.io/mac.output.archive.bytes", size),
	)
	return err
}

func openOutputArchive(name string) (*os.File, int64, error) {
	st, err := os.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, errors.New("expected a regular Mac output archive")
	}
	archive, err := os.Open(name)
	return archive, st.Size(), err
}

func validateWorkspaceOutputs(ctx context.Context, name string, outputs []string) (_ int, _ int64, rerr error) {
	archive, size, err := openOutputArchive(name)
	if err != nil {
		return 0, 0, err
	}
	defer func() { rerr = errors.Join(rerr, archive.Close()) }()
	return walkWorkspaceOutputs(ctx, archive, size, outputs, nil)
}

func walkWorkspaceOutputs(ctx context.Context, archive io.Reader, archiveBytes int64, outputs []string, visit func(string, *tar.Header, io.Reader) error) (int, int64, error) {
	tr := tar.NewReader(workspaceReader{ctx, io.LimitReader(archive, archiveBytes)})
	entries := make(map[string]byte)
	parents := make(map[string]bool)
	var bytes int64
	fullWorkspace := slices.Equal(outputs, []string{"."})
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return len(entries), bytes, nil
		}
		if err != nil {
			return 0, 0, err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if fullWorkspace {
			name = strings.TrimPrefix(name, "./")
			if h.Typeflag == tar.TypeLink {
				h.Linkname = strings.TrimPrefix(h.Linkname, "./")
			}
			if name == "." && h.Typeflag != tar.TypeDir {
				return 0, 0, errors.New("the Mac workspace root must be a directory")
			}
		}
		if err := LocalPath(name, fullWorkspace); err != nil {
			return 0, 0, err
		}
		if !slices.ContainsFunc(outputs, func(decl string) bool { return decl == "." || name == decl || strings.HasPrefix(name, decl+"/") }) {
			return 0, 0, fmt.Errorf("undeclared Mac output %q", name)
		}
		if _, ok := entries[name]; ok {
			return 0, 0, fmt.Errorf("duplicate Mac output %q", name)
		}
		if parents[name] && h.Typeflag != tar.TypeDir {
			return 0, 0, fmt.Errorf("output has a non-directory ancestor %q", name)
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if typ, ok := entries[parent]; ok && typ != tar.TypeDir {
				return 0, 0, fmt.Errorf("output has a non-directory ancestor %q", parent)
			}
			parents[parent] = true
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeSymlink:
		case tar.TypeReg:
			if h.Size < 0 || h.Size > archiveBytes-bytes {
				return 0, 0, fmt.Errorf("invalid Mac output size for %q", name)
			}
			bytes += h.Size
		case tar.TypeLink:
			if entries[h.Linkname] != tar.TypeReg {
				return 0, 0, fmt.Errorf("invalid hard-link target %q for Mac output %q", h.Linkname, name)
			}
		default:
			return 0, 0, fmt.Errorf("unsupported Mac output file type at %q", name)
		}
		entries[name] = h.Typeflag
		if visit != nil {
			if err := visit(name, h, tr); err != nil {
				return 0, 0, err
			}
		}
	}
}

func readWorkspaceOutputs(ctx context.Context, archive io.Reader, archiveBytes int64, root string, outputs []string) (_ int, _ int64, rerr error) {
	dst, err := os.OpenRoot(root)
	if err != nil {
		return 0, 0, err
	}
	defer func() { rerr = errors.Join(rerr, dst.Close()) }()
	var directories []directoryMetadata
	entries, bytes, err := walkWorkspaceOutputs(ctx, archive, archiveBytes, outputs, func(name string, h *tar.Header, data io.Reader) error {
		if err := createOutputParents(dst, path.Dir(name)); err != nil {
			return err
		}
		nativeName := filepath.FromSlash(name)
		switch h.Typeflag {
		case tar.TypeDir:
			if name != "." {
				if err := dst.Mkdir(nativeName, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
					return err
				}
			}
			st, err := dst.Lstat(nativeName)
			if err != nil {
				return err
			}
			if !st.IsDir() {
				return fmt.Errorf("expected Mac output %q to be a directory", name)
			}
			directories = append(directories, directoryMetadata{nativeName, h})
			return nil
		case tar.TypeReg:
			f, err := dst.OpenFile(nativeName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, data, h.Size)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := dst.Symlink(h.Linkname, nativeName); err != nil {
				return err
			}
		case tar.TypeLink:
			return dst.Link(filepath.FromSlash(h.Linkname), nativeName)
		}
		return restoreOutputMetadata(dst, nativeName, h)
	})
	if err != nil {
		return 0, 0, err
	}
	// Apply metadata after all children have been written. A directory may be
	// read-only, and creating a child changes the directory timestamp.
	for _, entry := range slices.Backward(directories) {
		if err := restoreOutputMetadata(dst, entry.name, entry.header); err != nil {
			return 0, 0, err
		}
	}
	return entries, bytes, nil
}

// Never traverse a symlink when creating a descendant of an output node.
func createOutputParents(dst *os.Root, parent string) error {
	if parent == "." {
		return nil
	}
	cur := ""
	for _, elem := range strings.Split(parent, "/") {
		cur = filepath.Join(cur, elem)
		st, err := dst.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			if err := dst.Mkdir(cur, 0755); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if !st.IsDir() {
			return fmt.Errorf("output has a non-directory ancestor %q", cur)
		}
	}
	return nil
}

func restoreOutputMetadata(root *os.Root, name string, h *tar.Header) error {
	nativeName := filepath.Join(root.Name(), name)
	if err := restoreWorkspaceAttributes(nativeName, h.PAXRecords); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeSymlink {
		return setSymlinkTime(nativeName, h.ModTime)
	}
	mode := fs.FileMode(h.Mode & 0777)
	if h.Mode&01000 != 0 {
		mode |= os.ModeSticky
	}
	if err := root.Chmod(name, mode); err != nil {
		return err
	}
	return root.Chtimes(name, h.ModTime, h.ModTime)
}
