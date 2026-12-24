package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	containerdfs "github.com/containerd/continuity/fs"
	"github.com/dagger/dagger/internal/buildkit/session/filesync"
	"github.com/dagger/dagger/internal/fsutil"
	fstypes "github.com/dagger/dagger/internal/fsutil/types"
	"github.com/dagger/dagger/util/patternmatcher"
	telemetry "github.com/dagger/otel-go"
	"github.com/moby/sys/user"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/pathutil"
	"github.com/dagger/dagger/engine/ripgrep"
	"github.com/dagger/dagger/internal/replacefile"
	"github.com/dagger/dagger/util/fsxutil"
	"github.com/dagger/dagger/util/grpcutil"
)

// extractTraceContext extracts W3C trace context from gRPC incoming metadata,
// returning a context with the remote span as parent. This allows client-side
// code to create child spans of engine-side operations.
func extractTraceContext(ctx context.Context) context.Context {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	return telemetry.Propagator.Extract(ctx, metadataCarrier(md))
}

// metadataCarrier adapts gRPC metadata.MD to propagation.TextMapCarrier.
// Unlike propagation.HeaderCarrier (which wraps http.Header and title-cases
// keys), this keeps keys lowercase as required by gRPC metadata.
type metadataCarrier metadata.MD

func (mc metadataCarrier) Get(key string) string {
	vals := metadata.MD(mc).Get(key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func (mc metadataCarrier) Set(key, value string) {
	metadata.MD(mc).Set(key, value)
}

func (mc metadataCarrier) Keys() []string {
	keys := make([]string, 0, len(mc))
	for k := range mc {
		keys = append(keys, k)
	}
	return keys
}

type Filesyncer struct {
	uid, gid uint32
}

func NewFilesyncer() (Filesyncer, error) {
	f := Filesyncer{
		uid: uint32(os.Getuid()),
		gid: uint32(os.Getgid()),
	}

	return f, nil
}

func (f Filesyncer) AsSource() FilesyncSource {
	return FilesyncSource(f)
}

func (f Filesyncer) AsTarget() FilesyncTarget {
	return FilesyncTarget(f)
}

type FilesyncSource Filesyncer

func (s FilesyncSource) Register(server *grpc.Server) {
	filesync.RegisterFileSyncServer(server, s)
}

func (s FilesyncSource) TarStream(stream filesync.FileSync_TarStreamServer) error {
	return fmt.Errorf("tarstream not supported")
}

// FindUp looks for each requested name in the start directory and then in each
// parent up to the root, answering in one call what would otherwise take one
// stat per name and level. A name found is reported with the absolute path of
// its directory, the same path a stat of it returns.
func (s FilesyncSource) FindUp(ctx context.Context, req *filesync.FindUpRequest) (*filesync.FindUpResponse, error) {
	start, err := Filesyncer(s).fullRootPathAndBaseName(req.Start, false)
	if err != nil {
		return nil, fmt.Errorf("get full root path: %w", err)
	}
	return findUp(start, req.Names, protectedIdentities().visible)
}

// findUp searches start and its parents for names. A non-nil searchable stops
// the search at the first directory that it rejects, and a name whose path it
// rejects is not found.
func findUp(start string, names []string, searchable func(path string) bool) (*filesync.FindUpResponse, error) {
	remaining := make(map[string]struct{}, len(names))
	for _, name := range names {
		remaining[name] = struct{}{}
	}
	found := make(map[string]string, len(remaining))
	for dir := start; len(remaining) > 0; {
		if searchable != nil && !searchable(dir) {
			break
		}
		for name := range remaining {
			p := filepath.Join(dir, name)
			if searchable != nil && !searchable(p) {
				continue
			}
			if _, err := fsutil.Stat(p); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("stat %s: %w", p, err)
			}
			found[name] = filepath.ToSlash(filepath.Dir(p))
			delete(remaining, name)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return &filesync.FindUpResponse{
		Start: filepath.ToSlash(start),
		Found: found,
	}, nil
}

func (s FilesyncSource) DiffCopy(stream filesync.FileSync_DiffCopyServer) error {
	ctx := extractTraceContext(stream.Context())

	opts, err := engine.LocalImportOptsFromContext(ctx)
	if err != nil {
		return fmt.Errorf("get local import opts: %w", err)
	}

	absPath, err := Filesyncer(s).fullRootPathAndBaseName(opts.Path, opts.StatResolvePath)
	if err != nil {
		return fmt.Errorf("get full root path: %w", err)
	}

	keys := protectedIdentities()
	if keys.protected(absPath) {
		if opts.StatPathOnly || opts.GetAbsPathOnly {
			return status.Error(codes.NotFound, "file not found")
		}
		return identityDenied()
	}
	switch {
	case opts.GetAbsPathOnly:
		return stream.SendMsg(&fstypes.Stat{
			Path: filepath.ToSlash(absPath),
		})
	case opts.StatPathOnly:
		stat, err := fsutil.Stat(absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return status.Errorf(codes.NotFound, "stat path: %s", err)
			}
			return fmt.Errorf("stat path: %w", err)
		}

		if opts.StatReturnAbsPath {
			stat.Path = absPath
		}

		stat.Path = filepath.ToSlash(stat.Path)
		return stream.SendMsg(stat)

	case opts.SearchOpts != nil:
		return sendHostSearch(ctx, stream, absPath, opts.SearchOpts, keys)

	case opts.GlobPattern != "":
		// Walk the directory and match files against the glob pattern
		matches, err := globHostPath(ctx, absPath, opts.GlobPattern)
		if err != nil {
			return fmt.Errorf("glob: %w", err)
		}
		matches = slices.DeleteFunc(matches, func(name string) bool { return keys.protected(filepath.Join(absPath, name)) })
		data, err := json.Marshal(matches)
		if err != nil {
			return fmt.Errorf("marshal glob results: %w", err)
		}
		return stream.SendMsg(&filesync.BytesMessage{Data: data})

	case opts.ReadSingleFileOnly:
		// just stream the file bytes to the caller
		file, err := os.Open(absPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return status.Errorf(codes.NotFound, "read path: %s", err)
			}
			return fmt.Errorf("read file: %w", err)
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if keys.sameFile(info) {
			return identityDenied()
		}
		fileContents, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		if len(fileContents) > int(opts.MaxFileSize) {
			// NOTE: can lift this size restriction by chunking if ever needed
			return fmt.Errorf("file contents too large: %d > %d", len(fileContents), opts.MaxFileSize)
		}
		return stream.SendMsg(&filesync.BytesMessage{Data: fileContents})

	default:
		// otherwise, do the whole directory sync back to the caller
		fs, err := fsutil.NewFS(absPath)
		if err != nil {
			return err
		}
		fs = identityFS{FS: fs, files: keys}
		filteredFS, err := fsutil.NewFilterFS(fs, &fsutil.FilterOpt{
			IncludePatterns: opts.IncludePatterns,
			ExcludePatterns: opts.ExcludePatterns,
			FollowPaths:     opts.FollowPaths,
			Map: func(p string, st *fstypes.Stat) fsutil.MapResult {
				if keys.exclude(filepath.Join(absPath, p), st.Size_, os.FileMode(st.Mode)) {
					return fsutil.MapResultExclude
				}
				normalizeLocalImportStat(st)
				return fsutil.MapResultKeep
			},
		})
		if opts.UseGitIgnore {
			filteredFS, err = fsxutil.NewGitIgnoreMarkedFS(filteredFS, fsxutil.NewGitIgnoreMatcherWithOverrides(fs, opts.GitIgnoreOverrides))
			if err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		if len(opts.GitIgnoreOverrides) > 0 {
			if err := stream.SendHeader(metadata.Pairs(engine.GitIgnoreOverridesHeader, "true")); err != nil {
				return err
			}
		}
		return fsutil.Send(stream.Context(), stream, filteredFS, nil)
	}
}

func sendHostSearch(ctx context.Context, stream filesync.FileSync_DiffCopyServer, absPath string, opts *engine.LocalSearchOpts, keys identityFiles) error {
	if len(keys.keys) > 0 && keys.overlaps(absPath) {
		return identityDenied()
	}
	// Run ripgrep (or grep fallback) on the host
	results, err := searchHostPath(ctx, absPath, opts)
	for _, result := range results {
		if keys.protected(filepath.Join(absPath, result.FilePath)) {
			return identityDenied()
		}
	}
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}
	// Without HTML escaping, which would make each <, > and & six bytes.
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(results); err != nil {
		return fmt.Errorf("marshal search results: %w", err)
	}
	if data.Len() > maxSearchResultsMessage {
		// The budgets estimate the results' size; escaping can still
		// make them too large to send.
		unit := "lines"
		if opts.FilesOnly {
			unit = "files"
		}
		return fmt.Errorf("search: %w", &ripgrep.BudgetError{Unit: unit, MaxBytes: ripgrep.DefaultMaxBytes, Limited: opts.Limit != nil})
	}
	return stream.SendMsg(&filesync.BytesMessage{Data: data.Bytes()})
}

func normalizeLocalImportStat(st *fstypes.Stat) {
	st.Uid = 0
	st.Gid = 0
	st.Xattrs = nil
	// A symlink has permission bits of its own on some hosts (on macOS, those
	// of the umask it was created under). On Linux it is always 0777, which is
	// what the engine's mirror holds whatever was sent, so send that.
	if os.FileMode(st.Mode)&os.ModeSymlink != 0 {
		st.Mode |= uint32(os.ModePerm)
	}
}

type FilesyncTarget Filesyncer

func (t FilesyncTarget) Register(server *grpc.Server) {
	filesync.RegisterFileSendServer(server, t)
}

func (t FilesyncTarget) DiffCopy(stream filesync.FileSend_DiffCopyServer) (rerr error) {
	opts, err := engine.LocalExportOptsFromContext(stream.Context())
	if err != nil {
		return fmt.Errorf("get local export opts: %w", err)
	}

	absPath, err := Filesyncer(t).fullRootPathAndBaseName(opts.Path, false)
	if err != nil {
		return fmt.Errorf("get full root path: %w", err)
	}

	keys := protectedIdentities()
	if keys.protected(absPath) || (!opts.IsFileStream && keys.overlaps(absPath)) {
		return identityDenied()
	}
	if err := removeExportPaths(absPath, opts.RemovePaths, keys); err != nil {
		return err
	}

	if !opts.IsFileStream {
		// we're writing a full directory tree, normal fsutil.Receive is good
		if err := user.MkdirAllAndChown(filepath.FromSlash(absPath), 0o700, int(t.uid), int(t.gid), user.WithOnlyNew); err != nil {
			return fmt.Errorf("failed to create synctarget dest dir %s: %w", absPath, err)
		}

		err := fsutil.Receive(stream.Context(), stream, absPath, fsutil.ReceiveOpt{
			Merge: opts.Merge,
			Filter: func(path string, stat *fstypes.Stat) bool {
				stat.Uid = t.uid
				stat.Gid = t.gid
				return true
			},
		})
		if err != nil {
			return fmt.Errorf("failed to receive fs changes: %w", err)
		}
		return nil
	}

	// This is either a file export or a container tarball export, we'll just be receiving BytesMessages with
	// the contents and can write them directly to the destination path.

	// If the dest is a directory that already exists, we will never delete it and replace it with the file.
	// However, if allowParentDirPath is set, we will write the file underneath that existing directory.
	// But if allowParentDirPath is not set, which is the default setting in our API right now, we will return
	// an error when path is a pre-existing directory.
	allowParentDirPath := opts.AllowParentDirPath

	// File exports specifically (as opposed to container tar exports) have an original filename that we will
	// use in the case where dest is a directory and allowParentDirPath is set, in which case we need to know
	// what to name the file underneath the pre-existing directory.
	fileOriginalName := opts.FileOriginalName

	var destParentDir string
	var finalDestPath string
	stat, err := os.Stat(absPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// we are writing the file to a new path
		destParentDir = filepath.Dir(absPath)
		finalDestPath = absPath
	case err != nil:
		// something went unrecoverably wrong if stat failed and it wasn't just because the path didn't exist
		return fmt.Errorf("failed to stat synctarget dest %s: %w", absPath, err)
	case !stat.IsDir():
		// we are overwriting an existing file
		destParentDir = filepath.Dir(absPath)
		finalDestPath = absPath
	case !allowParentDirPath:
		// we are writing to an existing directory, but allowParentDirPath is not set, so fail
		return fmt.Errorf("destination %q is a directory; must be a file path unless allowParentDirPath is set", absPath)
	default:
		// we are writing to an existing directory, and allowParentDirPath is set,
		// so write the file under the directory using the same file name as the source file
		if fileOriginalName == "" {
			// NOTE: we could instead just default to some name like container.tar or something if desired
			return fmt.Errorf("cannot export container tar to existing directory %q", absPath)
		}
		destParentDir = absPath
		finalDestPath = filepath.Join(destParentDir, fileOriginalName)
	}

	if keys.overlaps(finalDestPath) {
		return identityDenied()
	}
	if err := user.MkdirAllAndChown(filepath.FromSlash(destParentDir), 0o700, int(t.uid), int(t.gid), user.WithOnlyNew); err != nil {
		return fmt.Errorf("failed to create synctarget dest dir %s: %w", absPath, err)
	}

	if opts.FileMode == 0 {
		opts.FileMode = 0o600
	}
	destF, removeTemp, err := createSyncTargetFile(destParentDir, finalDestPath, opts.ReplaceAtomically, opts.FileMode)
	if err != nil {
		return fmt.Errorf("failed to create synctarget dest file %s: %w", finalDestPath, err)
	}
	defer removeTemp() // after a successful rename, a no-op
	defer destF.Close()
	writePath := destF.Name()
	if runtime.GOOS != "windows" {
		if err := destF.Chown(int(t.uid), int(t.gid)); err != nil {
			return fmt.Errorf("failed to chown synctarget dest file %s: %w", writePath, err)
		}
	}

	for {
		msg := filesync.BytesMessage{}
		if err := stream.RecvMsg(&msg); err != nil {
			if !errors.Is(err, io.EOF) {
				return err
			}
			if !opts.ReplaceAtomically {
				return nil
			}
			if err := destF.Close(); err != nil {
				return fmt.Errorf("failed to write synctarget dest file %s: %w", writePath, err)
			}
			if err := replacefile.Rename(writePath, finalDestPath); err != nil {
				return fmt.Errorf("failed to replace synctarget dest file %s: %w", finalDestPath, err)
			}
			return nil
		}
		if _, err := destF.Write(msg.Data); err != nil {
			return err
		}
	}
}

// createSyncTargetFile opens the file DiffCopy writes into. With
// replaceAtomically it is a temp file beside finalDestPath, to be renamed over
// it once complete, and removeTemp removes it; otherwise it is finalDestPath
// itself, truncated, and removeTemp does nothing.
func createSyncTargetFile(destParentDir, finalDestPath string, replaceAtomically bool, mode os.FileMode) (_ *os.File, removeTemp func(), _ error) {
	if !replaceAtomically {
		f, err := os.OpenFile(finalDestPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		return f, func() {}, err
	}
	f, err := os.CreateTemp(destParentDir, "."+filepath.Base(finalDestPath)+".*.tmp")
	if err != nil {
		return nil, nil, err
	}
	removeTemp = func() { os.Remove(f.Name()) }
	if err := f.Chmod(mode); err != nil {
		f.Close()
		removeTemp()
		return nil, nil, err
	}
	return f, removeTemp, nil
}

func removeExportPaths(absPath string, paths []string, keys identityFiles) error {
	for _, removePath := range paths {
		isDir := strings.HasSuffix(removePath, "/")
		cleanRemovePath, err := safeLocalExportRemovePath(absPath, removePath)
		if err != nil {
			return err
		}
		removePath = cleanRemovePath
		if keys.overlaps(removePath) {
			return identityDenied()
		}
		if isDir {
			if err := os.RemoveAll(removePath); err != nil {
				return fmt.Errorf("remove path %s: %w", removePath, err)
			}
		} else {
			if err := os.Remove(removePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove path %s: %w", removePath, err)
			}
		}
	}
	return nil
}

func safeLocalExportRemovePath(absRoot, removePath string) (string, error) {
	if filepath.IsAbs(removePath) || filepath.VolumeName(removePath) != "" {
		return "", fmt.Errorf("invalid remove path %q: absolute paths are not allowed", removePath)
	}
	if strings.Contains(removePath, `\`) {
		return "", fmt.Errorf("invalid remove path %q: backslashes are not allowed in diff paths", removePath)
	}

	cleanRel := path.Clean(strings.TrimSuffix(removePath, "/"))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
		return "", fmt.Errorf("invalid remove path %q: escapes export root", removePath)
	}

	target := filepath.Join(absRoot, filepath.FromSlash(cleanRel))
	rel, err := filepath.Rel(absRoot, target)
	if err != nil {
		return "", fmt.Errorf("validate remove path %q: %w", removePath, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid remove path %q: escapes export root", removePath)
	}
	return target, nil
}

func (f Filesyncer) fullRootPathAndBaseName(reqPath string, fullyResolvePath bool) (_ string, err error) {
	// NOTE: filepath.Clean also handles calling FromSlash (relevant when this is a Windows client)
	reqPath = filepath.Clean(reqPath)

	if home, err := os.UserHomeDir(); err == nil {
		if p, err := pathutil.ExpandHomeDir(home, reqPath); err == nil {
			reqPath = p
		}
	}

	rootPath, err := pathutil.Abs(reqPath)
	if err != nil {
		return "", fmt.Errorf("get abs path: %w", err)
	}
	if fullyResolvePath {
		rootPath, err = filepath.EvalSymlinks(rootPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", status.Errorf(codes.NotFound, "eval symlinks: %s", err)
			}
			return "", fmt.Errorf("eval symlinks: %w", err)
		}
	}
	return rootPath, nil
}

type FilesyncSourceProxy struct {
	Client filesync.FileSyncClient
}

func (s FilesyncSourceProxy) Register(server *grpc.Server) {
	filesync.RegisterFileSyncServer(server, s)
}

func (s FilesyncSourceProxy) TarStream(stream filesync.FileSync_TarStreamServer) error {
	return fmt.Errorf("tarstream not supported")
}

func (s FilesyncSourceProxy) FindUp(ctx context.Context, req *filesync.FindUpRequest) (*filesync.FindUpResponse, error) {
	return s.Client.FindUp(grpcutil.IncomingToOutgoingContext(ctx), req)
}

func (s FilesyncSourceProxy) DiffCopy(stream filesync.FileSync_DiffCopyServer) error {
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(errors.New("proxy filesync source done"))

	clientStream, err := s.Client.DiffCopy(grpcutil.IncomingToOutgoingContext(ctx))
	if err != nil {
		return fmt.Errorf("create client filesync source diffcopy stream: %w", err)
	}

	// Forward capabilities before the first packet commits response headers.
	headers, err := clientStream.Header()
	if err != nil {
		return fmt.Errorf("read client filesync source headers: %w", err)
	}
	if err := stream.SendHeader(headers); err != nil {
		return fmt.Errorf("forward client filesync source headers: %w", err)
	}

	return grpcutil.ProxyStream[anypb.Any](ctx, clientStream, stream)
}

// localSearchPath turns a search path into a host path relative to the search
// root, refusing one that would escape it.
//
// Search paths are slash-separated and rooted at the search root whatever the
// host OS, so a leading "/" is trimmed before the host's rules apply. Testing
// filepath.IsAbs instead left "/" untouched on Windows, where an absolute path
// needs a volume: it then cleaned to `\`, which is not local.
func localSearchPath(p string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(p, "/")))
	if !filepath.IsLocal(cleaned) {
		return "", fmt.Errorf("path cannot escape search root: %s", p)
	}
	return cleaned, nil
}

// searchHostPath runs ripgrep (or falls back to grep) on the host filesystem
// and returns structured search results.
func searchHostPath(ctx context.Context, root string, opts *engine.LocalSearchOpts) ([]engine.LocalSearchResult, error) {
	// Validate and normalize explicit search paths so they can't escape root,
	// the same way Directory.search does.
	for i, p := range opts.Paths {
		cleaned, err := localSearchPath(p)
		if err != nil {
			return nil, err
		}

		// Resolve symlinks scoped to root so a symlinked path operand can't
		// point outside the root either.
		resolved, err := containerdfs.RootPath(root, cleaned)
		if err != nil {
			return nil, fmt.Errorf("resolve search path %q: %w", p, err)
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return nil, fmt.Errorf("resolve search path %q: %w", p, err)
		}
		opts.Paths[i] = rel
	}

	rgPath, err := exec.LookPath("rg")
	if err == nil {
		return searchWithRipgrep(ctx, root, rgPath, opts)
	}
	return searchWithGrep(ctx, root, opts)
}

// ripgrepArgs converts search options into ripgrep CLI arguments.
func ripgrepArgs(opts *engine.LocalSearchOpts) []string {
	var args []string
	if opts.Literal {
		args = append(args, "--fixed-strings")
	}
	if opts.Multiline {
		args = append(args, "--multiline")
	}
	if opts.Dotall {
		args = append(args, "--multiline-dotall")
	}
	if opts.Insensitive {
		args = append(args, "--ignore-case")
	}
	if !opts.SkipIgnored {
		args = append(args, "--no-ignore")
	}
	if !opts.SkipHidden {
		args = append(args, "--hidden")
	}
	if opts.FilesOnly {
		args = append(args, "--files-with-matches")
	} else {
		args = append(args, "--json")
	}
	args = append(args, "--regexp="+opts.Pattern)
	args = append(args, "--no-follow")

	for _, glob := range opts.Globs {
		args = append(args, "--glob="+glob)
	}
	if len(opts.Paths) > 0 {
		args = append(args, "--")
		args = append(args, opts.Paths...)
	}
	return args
}

// parseRipgrepFiles reads --files-with-matches output, one path per line,
// within the search's limit and budgets. It reports whether it stopped early
// on reaching the limit.
func parseRipgrepFiles(r io.Reader, opts ripgrep.Options) (results []engine.LocalSearchResult, limitReached bool, err error) {
	limitReached, err = ripgrep.ParseFiles(r, opts, func(path string) error {
		results = append(results, engine.LocalSearchResult{FilePath: filepath.ToSlash(path)})
		return nil
	})
	return results, limitReached, err
}

// parseRipgrepJSON reads --json output and collects its matches within the
// search's limit and budgets. It reports whether it stopped early on reaching
// the limit.
func parseRipgrepJSON(r io.Reader, opts ripgrep.Options) (results []engine.LocalSearchResult, limitReached bool, err error) {
	limitReached, err = ripgrep.ParseJSON(r, opts, func(m ripgrep.Result) error {
		result := engine.LocalSearchResult{
			// Search results are slash-separated, like search paths and glob
			// results; ripgrep prints host paths, with backslashes on Windows.
			FilePath:       filepath.ToSlash(m.Path),
			LineNumber:     m.LineNumber,
			AbsoluteOffset: m.AbsoluteOffset,
			MatchedLines:   m.Lines,
		}
		for _, sm := range m.Submatches {
			result.Submatches = append(result.Submatches, engine.LocalSearchSubmatch{
				Text:  sm.Text,
				Start: sm.Start,
				End:   sm.End,
			})
		}
		results = append(results, result)
		return nil
	})
	return results, limitReached, err
}

// searchParseOptions are the limit and budgets a host search runs within:
// ripgrep's defaults, which keep its results well under the gRPC message
// size limit they are sent back to the engine in.
func searchParseOptions(opts *engine.LocalSearchOpts) ripgrep.Options {
	return ripgrep.Options{Limits: ripgrep.DefaultLimits(), Limit: opts.Limit}
}

// maxSearchResultsMessage is the most search results sent back in one
// message: under the 16 MiB a gRPC receiver accepts by default.
const maxSearchResultsMessage = 15 << 20

func searchWithRipgrep(ctx context.Context, root string, rgPath string, opts *engine.LocalSearchOpts) (results []engine.LocalSearchResult, rerr error) {
	args := ripgrepArgs(opts)

	// Create an OTel span for the command execution
	ctx, span := otel.Tracer(InstrumentationLibrary).Start(ctx, "exec "+strings.Join(append([]string{rgPath}, args...), " "),
		telemetry.Encapsulated())
	defer telemetry.EndWithCause(span, &rerr)

	cmd := exec.CommandContext(ctx, rgPath, args...)
	cmd.Dir = root

	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close()

	var errBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(&errBuf, stdio.Stderr)

	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	// ripgrep's stdout is not copied to the span: the engine logs the
	// results it gets back, and the raw JSON is ~40 times larger than the
	// text it matched when every byte is a submatch.
	var parseErr error
	var limitReached bool
	if opts.FilesOnly {
		results, limitReached, parseErr = parseRipgrepFiles(out, searchParseOptions(opts))
	} else {
		results, limitReached, parseErr = parseRipgrepJSON(out, searchParseOptions(opts))
	}

	if limitReached || parseErr != nil {
		// We stopped reading before EOF: stop ripgrep, rather than leave it
		// to run on until its next write fails, or block forever once the
		// pipe buffer fills, which would turn the Wait below into a deadlock.
		_ = cmd.Process.Kill()
		out.Close()
		_ = cmd.Wait()
		if parseErr != nil {
			if !ripgrep.IsBudgetError(parseErr) && errBuf.Len() > 0 {
				parseErr = errors.Join(parseErr, fmt.Errorf("ripgrep error: %s", errBuf.String()))
			}
			return nil, parseErr
		}
		// The results we collected are complete.
		return results, nil
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
			// Exit code 1 means no matches
			return []engine.LocalSearchResult{}, nil
		}
		if errBuf.Len() > 0 {
			// "No files were searched" just means the filters (e.g. --glob)
			// excluded everything in this tree. That's an empty result, not a
			// failure: the caller merges these results with the workspace
			// overlay's, which may well contain a file that only exists there
			// (a pending edit that hasn't been written to the host yet).
			// Failing here made such files invisible to search even though
			// read/find served them fine.
			if engine.RipgrepNoFilesSearched(errBuf.String()) {
				return []engine.LocalSearchResult{}, nil
			}
			return nil, fmt.Errorf("ripgrep error: %s", errBuf.String())
		}
		return nil, waitErr
	}

	if results == nil {
		results = []engine.LocalSearchResult{}
	}
	return results, nil
}

// searchWithGrep searches with the options that GNU grep and busybox grep
// share. It does not report byte offsets, because busybox grep has no -b.
func searchWithGrep(ctx context.Context, root string, opts *engine.LocalSearchOpts) (results []engine.LocalSearchResult, rerr error) {
	var args []string
	args = append(args, "-r") // recursive
	args = append(args, "-n") // line numbers
	args = append(args, "-H") // file names, also for a single file

	if opts.Literal {
		args = append(args, "-F") // fixed strings
	} else {
		args = append(args, "-E") // extended regex
	}
	if opts.Insensitive {
		args = append(args, "-i")
	}
	if opts.FilesOnly {
		args = append(args, "-l") // files only
	}
	// Note: grep doesn't support --multiline, --dotall, --hidden, --no-ignore,
	// or --glob natively. We do our best.

	for _, glob := range opts.Globs {
		args = append(args, "--include="+glob)
	}

	args = append(args, "-e", opts.Pattern)

	// grep reads options after operands too, so "--" keeps a path such as
	// "-R" a file name.
	args = append(args, "--")
	if len(opts.Paths) > 0 {
		args = append(args, opts.Paths...)
	} else {
		args = append(args, ".")
	}

	// Create an OTel span for the command execution
	ctx, span := otel.Tracer(InstrumentationLibrary).Start(ctx, "exec grep "+strings.Join(args, " "),
		telemetry.Encapsulated())
	defer telemetry.EndWithCause(span, &rerr)

	cmd := exec.CommandContext(ctx, "grep", args...)
	cmd.Dir = root

	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close()

	cmd.Stderr = stdio.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	results, limitReached, parseErr := parseGrepOutput(out, opts.FilesOnly, searchParseOptions(opts))
	if limitReached || parseErr != nil {
		// Stop grep rather than leave it blocked on a pipe no one reads.
		_ = cmd.Process.Kill()
		out.Close()
		_ = cmd.Wait()
		if parseErr != nil {
			return nil, parseErr
		}
		return results, nil
	}
	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// No matches
			return []engine.LocalSearchResult{}, nil
		}
		return nil, fmt.Errorf("grep error: %w", err)
	}

	if results == nil {
		results = []engine.LocalSearchResult{}
	}
	return results, nil
}

// parseGrepOutput reads `grep -rnH` output (file:line:content), or `grep -l`
// output (one file per line) with filesOnly, within the search's limit and
// budgets, cutting long lines as ripgrep's results are. It reports whether it
// stopped early on reaching the limit.
func parseGrepOutput(r io.Reader, filesOnly bool, opts ripgrep.Options) (results []engine.LocalSearchResult, limitReached bool, err error) {
	unit := "lines"
	if filesOnly {
		unit = "files"
	}
	budget := ripgrep.NewBudget(opts.Limits, opts.Limit, unit)
	maxLine := opts.Limits.MaxLineBytes
	if maxLine > 0 {
		maxLine += 4096 // room for the file name and line number
	}
	errStop := errors.New("limit reached")
	err = ripgrep.ScanLines(r, maxLine, func(line string, dropped int) error {
		if line == "" {
			return nil
		}
		var result engine.LocalSearchResult
		if filesOnly {
			// Strip leading "./" if present
			result.FilePath = strings.TrimPrefix(filepath.ToSlash(line), "./")
		} else {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) < 3 {
				return nil
			}
			result.FilePath = strings.TrimPrefix(filepath.ToSlash(parts[0]), "./")
			fmt.Sscanf(parts[1], "%d", &result.LineNumber)
			result.MatchedLines = ripgrep.TruncateReadLine(parts[2], opts.Limits.MaxLineBytes, dropped) + "\n"
		}
		full, err := budget.Add(len(result.FilePath) + len(result.MatchedLines) + 64)
		if err != nil {
			return err
		}
		results = append(results, result)
		if full {
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) {
		return results, true, nil
	}
	return results, false, err
}

// globHostPath walks the directory at root and returns paths matching the
// given glob pattern. The returned paths are relative to root and use forward
// slashes. Directories are suffixed with "/".
func globHostPath(ctx context.Context, root string, pattern string) ([]string, error) {
	pat, err := patternmatcher.NewPattern(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid glob pattern: %w", err)
	}

	// Optimization: if the pattern has no wildcards, we can skip subtrees
	// that can't possibly match.
	patternChars := "*[]?^"
	if filepath.Separator != '\\' {
		patternChars += `\`
	}
	patStr := pat.String()
	// Strip one trailing ** or * glob. Stripping more could turn "a/*/**" or
	// "a/*/*" into the literal "a", which does not cover a/b.
	for _, suffix := range []string{string(filepath.Separator) + "**", string(filepath.Separator) + "*", "**", "*"} {
		if trimmed, ok := strings.CutSuffix(patStr, suffix); ok {
			patStr = trimmed
			break
		}
	}
	onlyPrefixIncludes := !strings.ContainsAny(patStr, patternChars)

	var matches []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, prevErr error) error {
		if prevErr != nil {
			return prevErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		match, err := pat.Match(rel)
		if err != nil {
			return err
		}

		if match {
			result := filepath.ToSlash(rel)
			if d.IsDir() {
				result += "/"
			}
			matches = append(matches, result)
		} else if d.IsDir() && onlyPrefixIncludes {
			dirSlash := rel + string(filepath.Separator)
			if !pat.Exclusion() {
				prefixSlash := patStr + string(filepath.Separator)
				if !strings.HasPrefix(prefixSlash, dirSlash) {
					return filepath.SkipDir
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if matches == nil {
		matches = []string{}
	}
	return matches, nil
}

type FilesyncTargetProxy struct {
	Client filesync.FileSendClient
}

func (s FilesyncTargetProxy) Register(server *grpc.Server) {
	filesync.RegisterFileSendServer(server, s)
}

func (s FilesyncTargetProxy) DiffCopy(stream filesync.FileSend_DiffCopyServer) error {
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(errors.New("proxy filesync target done"))

	clientStream, err := s.Client.DiffCopy(grpcutil.IncomingToOutgoingContext(ctx))
	if err != nil {
		return fmt.Errorf("create client filesync target diffcopy stream: %w", err)
	}

	return grpcutil.ProxyStream[anypb.Any](ctx, clientStream, stream)
}
