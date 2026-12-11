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
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/pkg/xattr"
	"go.opentelemetry.io/otel/attribute"
)

//go:embed workspace.pl
var workspaceScript []byte

//go:embed simulator.pl
var simulatorScript []byte

const (
	simulatorUsageFile = "simulator-usage"
)

// WorkspaceInput is a prepared workspace and its content identity. The data is
// on disk so an action can upload a large workspace with bounded memory.
type WorkspaceInput struct {
	Digest string
	dir    string
	// Byte offsets in input.tar for file contents already on the engine.
	payloads map[digest.Digest]int64
	// Native inputs refer to file bodies on an immutable snapshot mount.
	nativePayloads map[digest.Digest]string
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
	w, err := newWorkspaceInput()
	if err != nil {
		return nil, err
	}
	w.payloads = make(map[digest.Digest]int64)
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, w.Close())
		}
	}()
	f, err := os.Create(filepath.Join(w.dir, "input.tar"))
	if err != nil {
		return nil, err
	}
	manifest, err := os.Create(filepath.Join(w.dir, "input.paths"))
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
	entries, payloadBytes, err := writeWorkspace(ctx, src, archive, paths, w.payloads)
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

func newWorkspaceInput() (_ *WorkspaceInput, rerr error) {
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
	return w, nil
}

// WriteInputArchive writes a canonical tar archive of the files under root.
func WriteInputArchive(ctx context.Context, root string, dst io.Writer) error {
	_, _, err := writeWorkspace(ctx, root, dst, io.Discard, nil)
	return err
}

type archiveWriter struct {
	io.Writer
	offset int64
}

func (w *archiveWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.offset += int64(n)
	return n, err
}

func writeWorkspace(ctx context.Context, root string, dst, paths io.Writer, payloads map[digest.Digest]int64) (int, int64, error) {
	archive := &archiveWriter{Writer: dst}
	tw := tar.NewWriter(archive)
	copyBuffer := make([]byte, 32*1024)
	var entries int
	var bytes int64
	err := visitWorkspaceInputs(ctx, root, func(h *tar.Header, name string) error {
		if err := writeWorkspacePath(paths, h); err != nil {
			return err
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
		var body io.Writer = tw
		offset := archive.offset
		hash := sha256.New()
		if payloads != nil {
			body = io.MultiWriter(tw, hash)
		}
		n, err := io.CopyBuffer(body, workspaceReader{ctx, f}, copyBuffer)
		if payloads != nil && err == nil {
			payloads[digest.Digest{Hash: fmt.Sprintf("%x", hash.Sum(nil)), Size: n}] = offset
		}
		bytes += n
		return errors.Join(err, f.Close())
	})
	return entries, bytes, errors.Join(err, tw.Close())
}

func visitWorkspaceInputs(ctx context.Context, root string, visit func(*tar.Header, string) error) error {
	links := make(map[fileIdentity]string)
	return filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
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
		h.Name = rel
		normalizeWorkspaceInputHeader(h)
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
		return visit(h, name)
	})
}

func normalizeWorkspaceInputHeader(h *tar.Header) {
	h.Format = tar.FormatPAX
	h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
	h.Mode &= 01777
	h.ChangeTime, h.AccessTime = time.Time{}, time.Time{}
	if h.Name == "." {
		// The managed root's mount time is not supplied by the user.
		h.ModTime = time.Unix(0, 0)
	}
	if h.Typeflag == tar.TypeDir {
		h.Name += "/"
	}
}

func writeWorkspacePath(dst io.Writer, h *tar.Header) error {
	name := strings.TrimSuffix(h.Name, "/")
	if name == "." {
		return nil
	}
	kind := byte('F')
	if h.Typeflag == tar.TypeDir {
		kind = 'D'
	}
	_, err := fmt.Fprintf(dst, "%c%s\x00", kind, name)
	return err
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
		attr, ok := workspaceAttributeName(key)
		if !ok {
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

func workspaceAttributeName(key string) (string, bool) {
	encoded, ok := strings.CutPrefix(key, workspaceAttributePrefix)
	if !ok {
		return "", false
	}
	name, err := url.PathUnescape(encoded)
	return name, err == nil && safeWorkspaceAttribute(name)
}

type directoryMetadata struct {
	name   string
	header *tar.Header
}

func verifyCapturedWorkspace(ctx context.Context, output string) (rerr error) {
	tree, err := OpenWorkspaceTree(output)
	if err != nil {
		return err
	}
	dest, err := os.MkdirTemp(output, ".verify-workspace-")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, os.RemoveAll(dest)) }()
	// Verify filesystem metadata before saving a VM state. The result already
	// holds verified content blobs, so empty files suffice for this check.
	_, _, err = materializeWorkspace(dest, func(visit func(string, *tar.Header, io.Reader) error) (int, int64, error) {
		return tree.visit(ctx, ".", true, visit)
	})
	return err
}

func visitWorkspaceOutputHeaders(ctx context.Context, tr *tar.Reader, visit func(string, *tar.Header) error) (int, int64, error) {
	entries := make(map[string]byte)
	parents := make(map[string]bool)
	var bytes int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return len(entries), bytes, nil
		}
		if err != nil {
			return 0, 0, err
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if h.Typeflag == tar.TypeLink {
			h.Linkname = strings.TrimPrefix(h.Linkname, "./")
		}
		if name == "." && h.Typeflag != tar.TypeDir {
			return 0, 0, errors.New("the Mac workspace root must be a directory")
		}
		if err := LocalPath(name, true); err != nil {
			return 0, 0, err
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
			if h.Size < 0 || h.Size > math.MaxInt64-bytes {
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
		if err := visit(name, h); err != nil {
			return 0, 0, err
		}
	}
}

type visitWorkspaceEntries func(func(string, *tar.Header, io.Reader) error) (int, int64, error)

func materializeWorkspace(root string, entries visitWorkspaceEntries) (_ int, _ int64, rerr error) {
	dst, err := os.OpenRoot(root)
	if err != nil {
		return 0, 0, err
	}
	defer func() { rerr = errors.Join(rerr, dst.Close()) }()
	var directories []directoryMetadata
	count, bytes, err := entries(func(name string, h *tar.Header, data io.Reader) error {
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
	return count, bytes, nil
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
