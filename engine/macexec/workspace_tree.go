package macexec

import (
	"archive/tar"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/command"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/rexec"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	workspaceHeaders = "workspace-headers"
	workspaceBlobs   = "workspace-blobs"
	workspaceIndex   = "workspace-index-v2"
)

type workspaceRecord struct {
	Header tar.Header
	Hash   string
}

// omittedTarBodies restores the shape of a tar stream for archive/tar without
// reading file bodies. The worker sends extended records with their bodies
// intact, and omits regular file bodies and their padding.
type omittedTarBodies struct {
	headers io.Reader
	zeros   int64
	skipped int64
}

func (r *omittedTarBodies) Read(p []byte) (int, error) {
	if r.zeros == 0 {
		return r.headers.Read(p)
	}
	n := int(min(int64(len(p)), r.zeros))
	clear(p[:n])
	r.zeros -= int64(n)
	r.skipped += int64(n)
	return n, nil
}

func (r *omittedTarBodies) Seek(offset int64, whence int) (int64, error) {
	if whence != io.SeekCurrent || offset < 0 || offset > r.zeros {
		return -1, errors.New("invalid seek in Mac workspace headers")
	}
	r.zeros -= offset
	r.skipped += offset
	return r.skipped, nil
}

func downloadWorkspaceTree(ctx context.Context, c *rc.Client, ec *rexec.Context, src *WorkspaceInput, vmRoot, dest string, span trace.Span, hostBlobs *macHostBlobs, params *repb.RepMaxCdcParams, timing *command.TimeInterval) error {
	headerDigest, ok := ec.Metadata.OutputFileDigests[workspaceHeaders]
	if !ok {
		return errors.New("worker did not return Mac workspace headers")
	}
	payloadDigest, ok := ec.Metadata.OutputDirectoryDigests[workspaceBlobs]
	if !ok {
		return errors.New("worker did not return Mac workspace payloads")
	}
	if err := errors.Join(headerDigest.Validate(), payloadDigest.Validate()); err != nil {
		return err
	}
	payloadTree := &repb.Tree{}
	treeTransfer, err := c.ReadProto(ctx, payloadDigest, payloadTree)
	if err != nil {
		return err
	}
	outputs, err := c.FlattenTree(payloadTree, workspaceBlobs)
	if err != nil {
		return err
	}
	headerPath := filepath.Join(dest, workspaceHeaders)
	moved, err := c.ReadBlobToFile(ctx, headerDigest, headerPath)
	if err != nil {
		return err
	}
	defer os.Remove(headerPath)
	headers, err := os.Open(headerPath)
	if err != nil {
		return err
	}
	if ec.Result.Status != command.CacheHitResultStatus && span.IsRecording() && headerDigest.Size >= commandTimingSize {
		// The archive reader stops at the tar end markers. Timing follows
		// those markers and does not become part of the workspace index.
		var data [commandTimingSize]byte
		if _, err := headers.ReadAt(data[:], headerDigest.Size-commandTimingSize); err == nil {
			*timing = parseCommandTiming(data[:])
		}
	}
	records, blobs, bytes, err := indexWorkspaceHeaders(ctx, headers, outputs)
	if err := errors.Join(err, headers.Close()); err != nil {
		return err
	}
	dir := filepath.Join(dest, workspaceBlobs)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	retained, err := reuseWorkspacePayloads(ctx, src, dir, blobs)
	if err != nil {
		return err
	}
	transferred, err := c.DownloadFiles(ctx, dir, blobs)
	if err != nil {
		return err
	}
	// Batched CAS reads can accept a reported digest without hashing the body.
	// Verify new downloads before they become part of an action result.
	if err := verifyWorkspacePayloads(ctx, dir, blobs); err != nil {
		return err
	}
	span.SetAttributes(
		attribute.Int("dagger.io/mac.output.entries", len(records)),
		attribute.Int64("dagger.io/mac.output.bytes", bytes),
		attribute.Int64("dagger.io/mac.output.downloaded_bytes", treeTransfer.RealMoved+moved.RealMoved+transferred.RealMoved),
		attribute.Int64("dagger.io/mac.output.reused_bytes", retained),
	)
	if hostBlobs != nil && hostBlobs.retainOutputs {
		hostBlobs.retainWorkspacePayloads(ctx, dir, blobs, params)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return writeWorkspaceIndex(dest, vmRoot, records)
}

func indexWorkspaceHeaders(ctx context.Context, headers io.Reader, outputs map[string]*rc.TreeOutput) ([]workspaceRecord, map[digest.Digest]*rc.TreeOutput, int64, error) {
	stream := &omittedTarBodies{headers: headers}
	var records []workspaceRecord
	blobs := make(map[digest.Digest]*rc.TreeOutput)
	var number int
	_, bytes, err := visitWorkspaceOutputHeaders(ctx, tar.NewReader(stream), func(name string, h *tar.Header) error {
		h.Name = name
		record := workspaceRecord{Header: *h}
		if h.Typeflag == tar.TypeReg {
			if h.Size > math.MaxInt64-511-stream.skipped {
				return fmt.Errorf("invalid size for Mac workspace file %q", name)
			}
			stream.zeros = (h.Size + 511) &^ 511
			payload := path.Join(workspaceBlobs, strconv.Itoa(number))
			number++
			out := outputs[payload]
			if out == nil || out.IsEmptyDirectory || out.SymlinkTarget != "" || out.Digest.Size != h.Size {
				return fmt.Errorf("invalid payload for Mac workspace file %q", name)
			}
			if err := out.Digest.Validate(); err != nil {
				return fmt.Errorf("invalid digest for Mac workspace file %q: %w", name, err)
			}
			record.Hash = out.Digest.Hash
			blobs[out.Digest] = &rc.TreeOutput{Path: out.Digest.Hash, Digest: out.Digest}
		}
		records = append(records, record)
		return nil
	})
	if err != nil {
		return nil, nil, 0, err
	}
	if len(records) == 0 || records[0].Header.Name != "." {
		return nil, nil, 0, errors.New("missing Mac workspace root")
	}
	return records, blobs, bytes, nil
}

func reuseWorkspacePayloads(ctx context.Context, src *WorkspaceInput, dest string, blobs map[digest.Digest]*rc.TreeOutput) (int64, error) {
	var archive *os.File
	if src.nativePayloads == nil {
		var err error
		archive, err = os.Open(filepath.Join(src.dir, "input.tar"))
		if err != nil {
			return 0, err
		}
		defer archive.Close()
	}
	var retained int64
	for dg, out := range blobs {
		var body io.Reader
		var input *os.File
		if archive != nil {
			offset, ok := src.payloads[dg]
			if !ok {
				continue
			}
			body = io.NewSectionReader(archive, offset, dg.Size)
		} else {
			name, ok := src.nativePayloads[dg]
			if !ok {
				continue
			}
			var err error
			input, err = os.Open(name)
			if err != nil {
				return 0, err
			}
			body = input
		}
		file, err := os.OpenFile(filepath.Join(dest, out.Path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			_, err = io.CopyN(file, workspaceReader{ctx, body}, dg.Size)
			err = errors.Join(err, file.Close())
		}
		if input != nil {
			err = errors.Join(err, input.Close())
		}
		if err != nil {
			return 0, err
		}
		retained += dg.Size
		delete(blobs, dg)
	}
	return retained, nil
}

func verifyWorkspacePayloads(ctx context.Context, dir string, blobs map[digest.Digest]*rc.TreeOutput) error {
	for expected := range blobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := os.Open(filepath.Join(dir, expected.Hash))
		if err != nil {
			return err
		}
		actual, err := digest.NewFromReader(workspaceReader{ctx, f})
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		if actual != expected {
			return fmt.Errorf("the Mac workspace payload digest mismatch: got %s, expected %s", actual, expected)
		}
	}
	return ctx.Err()
}

type workspaceIndexData struct {
	VMRoot  string
	Records []workspaceRecord
}

func writeWorkspaceIndex(root, vmRoot string, records []workspaceRecord) error {
	f, err := os.Create(filepath.Join(root, workspaceIndex))
	if err != nil {
		return err
	}
	err = gob.NewEncoder(f).Encode(workspaceIndexData{VMRoot: vmRoot, Records: records})
	return errors.Join(err, f.Close())
}

// WorkspaceTree holds the metadata for an immutable Mac action result.
// File bodies stay in the result snapshot and are opened on demand.
type WorkspaceTree struct {
	root    string
	vmRoot  string
	records []workspaceRecord
	entries map[string]*workspaceRecord
}

func OpenWorkspaceTree(root string) (*WorkspaceTree, error) {
	f, err := os.Open(filepath.Join(root, workspaceIndex))
	if err != nil {
		return nil, err
	}
	tree := &WorkspaceTree{
		root: root, entries: make(map[string]*workspaceRecord),
	}
	var index workspaceIndexData
	err = gob.NewDecoder(f).Decode(&index)
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	tree.records, tree.vmRoot = index.Records, index.VMRoot
	for i := range tree.records {
		record := &tree.records[i]
		name := record.Header.Name
		tree.entries[name] = record
	}
	return tree, nil
}

// Resolve symlinks within the captured tree. Absolute targets use the
// snapshot root, with the original VM workspace prefix removed if present.
func (t *WorkspaceTree) resolve(name string) (*workspaceRecord, error) {
	if err := LocalPath(name, true); err != nil {
		return nil, err
	}
	pending := strings.Split(name, "/")
	var parent []string
	var followed int
	for len(pending) != 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parent) == 0 {
				return nil, fs.ErrNotExist
			}
			parent = parent[:len(parent)-1]
			continue
		}
		current := strings.Join(append(parent, part), "/")
		record := t.entries[current]
		if record == nil {
			return nil, fs.ErrNotExist
		}
		if record.Header.Typeflag == tar.TypeSymlink {
			followed++
			link := record.Header.Linkname
			if followed > 40 || link == "" {
				return nil, fmt.Errorf("cannot resolve Mac workspace symlink %q", current)
			}
			if path.IsAbs(link) {
				parent = nil
				switch {
				case t.vmRoot != "" && link == t.vmRoot:
					link = "."
				case t.vmRoot != "" && strings.HasPrefix(link, t.vmRoot+"/"):
					link = strings.TrimPrefix(link, t.vmRoot+"/")
				}
			}
			pending = append(strings.Split(link, "/"), pending...)
			continue
		}
		if len(pending) != 0 && record.Header.Typeflag != tar.TypeDir {
			return nil, fmt.Errorf("the Mac workspace path %q must be a directory", current)
		}
		parent = append(parent, part)
	}
	if len(parent) == 0 {
		return t.entries["."], nil
	}
	return t.entries[strings.Join(parent, "/")], nil
}

func (t *WorkspaceTree) fileRecord(record *workspaceRecord) *workspaceRecord {
	if record.Header.Typeflag == tar.TypeLink {
		return t.entries[record.Header.Linkname]
	}
	return record
}

func (t *WorkspaceTree) open(record *workspaceRecord) (*os.File, error) {
	return os.Open(filepath.Join(t.root, workspaceBlobs, record.Hash))
}

func (t *WorkspaceTree) ExtractFile(ctx context.Context, name, dest string) (rerr error) {
	ctx, span := startMacSpan(ctx, "materialize Mac workspace file")
	defer endMacSpan(span, &rerr)
	record, err := t.resolve(name)
	if err != nil {
		return err
	}
	record = t.fileRecord(record)
	if record.Header.Typeflag != tar.TypeReg {
		return fmt.Errorf("the Mac workspace path %q must be a regular file", name)
	}
	header := record.Header
	span.SetAttributes(attribute.Int64("dagger.io/mac.output.payload.bytes", header.Size))
	_, _, err = materializeWorkspace(filepath.Dir(dest), func(visit func(string, *tar.Header, io.Reader) error) (int, int64, error) {
		return 1, header.Size, t.withFile(ctx, record, filepath.Base(dest), &header, visit)
	})
	return err
}

func (t *WorkspaceTree) withFile(ctx context.Context, record *workspaceRecord, name string, h *tar.Header, visit func(string, *tar.Header, io.Reader) error) error {
	body, err := t.open(record)
	if err != nil {
		return err
	}
	err = visit(name, h, workspaceReader{ctx, body})
	return errors.Join(err, body.Close())
}

func (t *WorkspaceTree) Extract(ctx context.Context, name, dest string) (rerr error) {
	spanName := "materialize Mac workspace directory"
	if name == "." {
		spanName = "materialize Mac workspace"
	}
	ctx, span := startMacSpan(ctx, spanName)
	defer endMacSpan(span, &rerr)
	record, err := t.resolve(name)
	if err != nil {
		return err
	}
	if record.Header.Typeflag != tar.TypeDir {
		return fmt.Errorf("the Mac workspace path %q must be a directory", name)
	}
	base := record.Header.Name
	entries, bytes, err := materializeWorkspace(dest, func(visit func(string, *tar.Header, io.Reader) error) (int, int64, error) {
		return t.visit(ctx, base, false, visit)
	})
	span.SetAttributes(
		attribute.Int("dagger.io/mac.output.entries", entries),
		attribute.Int64("dagger.io/mac.output.payload.bytes", bytes),
	)
	return err
}

func (t *WorkspaceTree) visit(ctx context.Context, base string, metadataOnly bool, visit func(string, *tar.Header, io.Reader) error) (int, int64, error) {
	links := make(map[string]string)
	var entries int
	var bytes int64
	for i := range t.records {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		record := &t.records[i]
		name := record.Header.Name
		if base != "." && name != base && !strings.HasPrefix(name, base+"/") {
			continue
		}
		local := name
		if name == base {
			local = "."
		} else if base != "." {
			local = strings.TrimPrefix(name, base+"/")
		}
		h := record.Header
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeLink:
			file := t.fileRecord(record)
			if first, ok := links[file.Header.Name]; ok {
				h.Typeflag, h.Linkname, h.Size = tar.TypeLink, first, 0
				if err := visit(local, &h, nil); err != nil {
					return 0, 0, err
				}
			} else {
				links[file.Header.Name] = local
				h = file.Header
				if metadataOnly {
					h.Size = 0
					if err := visit(local, &h, strings.NewReader("")); err != nil {
						return 0, 0, err
					}
				} else {
					if err := t.withFile(ctx, file, local, &h, visit); err != nil {
						return 0, 0, err
					}
					bytes += h.Size
				}
			}
		default:
			if err := visit(local, &h, nil); err != nil {
				return 0, 0, err
			}
		}
		entries++
	}
	return entries, bytes, nil
}
