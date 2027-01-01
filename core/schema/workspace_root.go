package schema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// workspaceRootView is the first version with Workspace.withRoot.
const workspaceRootView = AfterVersion("v1.0.2")

// Workspace.withRoot places a workspace's project at a path of a larger
// filesystem, so that the other absolute paths name files outside the project.
//
// Those files are a workspace of their own, held by the project's
// (core.Workspace.Outside): an in-engine one, which starts with an empty /tmp.
// So they are read, edited, mounted over and searched by the same code as the
// project's, and nothing that describes or changes the project can reach them.
//
// No other field knows about roots. A call to a rooted workspace is one to the
// project, or to the workspace of outside files, with its path translated.

// rootedPath is where a path argument of a rooted workspace points.
type rootedPath struct {
	// path is relative to the project's root, or to the filesystem's root for
	// a path outside the project.
	path string
	// outside is set for a path outside the project.
	outside bool
	// above is set for a directory that holds the project, such as "/". It is
	// outside too.
	above bool
}

func (p rootedPath) abs() string {
	return path.Join("/", p.path)
}

// locateRootedPath resolves pathArg for a project at root, from its cwd.
func locateRootedPath(root, cwd, pathArg string) rootedPath {
	abs := filepath.ToSlash(strings.ReplaceAll(pathArg, `\`, "/"))
	if !path.IsAbs(abs) {
		abs = path.Join(root, filepath.ToSlash(cwd), abs)
	}
	abs = path.Clean(abs)
	if abs == root {
		return rootedPath{path: "."}
	}
	if rel, ok := strings.CutPrefix(abs, root+"/"); ok {
		return rootedPath{path: rel}
	}
	if abs == "/" {
		return rootedPath{path: ".", outside: true, above: true}
	}
	return rootedPath{
		path:    strings.TrimPrefix(abs, "/"),
		outside: true,
		above:   strings.HasPrefix(root, abs+"/"),
	}
}

// rootedFileFields read or write the path they are given, in the project or
// outside it.
var rootedFileFields = map[string]bool{
	"directory": true, "file": true,
	"withNewFile": true, "withFile": true, "withoutFile": true,
	"withNewDirectory": true, "withDirectory": true, "withoutDirectory": true,
	"withMountedDirectory": true, "withMountedFile": true, "withoutMount": true,
}

// rootedProjectPaths are the arguments of the other fields that name something
// in the project, by its path or otherwise.
var rootedProjectPaths = map[string][]string{
	"findRoots":          {"start"},
	"migrate":            {"modules"},
	"migrateModule":      {"path"},
	"moduleSource":       {"path"},
	"withClient":         {"module"},
	"withInitModule":     {"path"},
	"withModule":         {"ref"},
	"withoutModule":      {"name"},
	"withSdk":            {"ref"},
	"withSDK":            {"ref"},
	"withUpdatedModules": {"names", "source"},
	"withWorkdir":        {"path"},
}

// rootedWorkspaceFields makes every field of a workspace serve a rooted one. A
// root holds for one receiver only, so a workspace given as an argument loses
// its own.
func (s *workspaceSchema) rootedWorkspaceFields(fields dagql.Fields[*core.Workspace]) dagql.Fields[*core.Workspace] {
	for i, field := range fields {
		switch field.Spec.Name {
		case "withRoot", "root", "__withOutside":
			continue
		}
		resolve, key := field.Func, field.Spec.GetDynamicInput
		field.Func = func(ctx context.Context, self dagql.ObjectResult[*core.Workspace], args map[string]dagql.Input, view call.View) (dagql.AnyResult, error) {
			args, err := unrootWorkspaceArgs(ctx, args)
			if err != nil {
				return nil, err
			}
			if self.Self().ProjectRoot() == "" {
				return resolve(ctx, self, args, view)
			}
			return s.callRooted(ctx, self, field.Spec, args, view)
		}
		if key != nil {
			field.Spec.GetDynamicInput = func(ctx context.Context, self dagql.AnyResult, args map[string]dagql.Input, view call.View, req *dagql.CallRequest) error {
				if ws, ok := self.Unwrap().(*core.Workspace); ok && ws.ProjectRoot() != "" {
					// The call it makes has the key.
					req.DoNotCache = true
					return nil
				}
				return key(ctx, self, args, view, req)
			}
		}
		fields[i] = field
	}
	return fields
}

func unrootWorkspaceArgs(ctx context.Context, args map[string]dagql.Input) (map[string]dagql.Input, error) {
	unrooted := args
	for name, arg := range args {
		id, required := arg.(dagql.ID[*core.Workspace])
		if !required {
			opt, ok := arg.(dagql.Optional[dagql.ID[*core.Workspace]])
			if !ok || !opt.Valid {
				continue
			}
			id = opt.Value
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		ws, err := id.Load(ctx, srv)
		if err != nil {
			return nil, fmt.Errorf("argument %q: %w", name, err)
		}
		if ws.Self().ProjectRoot() == "" {
			continue
		}
		if ws, err = core.WorkspaceAtDefaultRoot(ctx, srv, ws); err != nil {
			return nil, err
		}
		unrootedID, err := ws.ID()
		if err != nil {
			return nil, err
		}
		unrooted = maps.Clone(unrooted)
		if id = dagql.NewID[*core.Workspace](unrootedID); required {
			unrooted[name] = id
		} else {
			unrooted[name] = dagql.Opt(id)
		}
	}
	return unrooted, nil
}

// rootedCall is a call to a rooted workspace.
type rootedCall struct {
	srv *dagql.Server
	// self is the rooted workspace, and project the same one without a root.
	self, project dagql.ObjectResult[*core.Workspace]
	spec          *dagql.FieldSpec
	args          map[string]dagql.Input
	view          call.View
}

func (s *workspaceSchema) callRooted(
	ctx context.Context,
	self dagql.ObjectResult[*core.Workspace],
	spec *dagql.FieldSpec,
	args map[string]dagql.Input,
	view call.View,
) (dagql.AnyResult, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	project, err := core.WorkspaceAtDefaultRoot(ctx, srv, self)
	if err != nil {
		return nil, err
	}
	c := &rootedCall{srv: srv, self: self, project: project, spec: spec, args: maps.Clone(args), view: view}
	if rootedFileFields[spec.Name] {
		return s.rootedFile(ctx, c)
	}
	switch spec.Name {
	case "withoutFiles":
		return c.withoutFiles(ctx)
	case "cwd":
		return dagql.NewResultForCurrentCall(ctx, dagql.NewString(path.Join(c.root(), filepath.ToSlash(self.Self().Cwd))))
	case "findUp":
		return c.findUp(ctx)
	case "glob":
		return c.glob(ctx)
	case "search":
		return s.rootedSearch(ctx, c)
	}
	for _, arg := range rootedProjectPaths[spec.Name] {
		if err := c.relativeArg(arg); err != nil {
			return nil, err
		}
	}
	return c.onProject(ctx)
}

// relativeArg makes the absolute paths in an argument relative, whether it is
// a string or a list.
func (c *rootedCall) relativeArg(name string) (err error) {
	arg, ok := c.args[name]
	if !ok {
		return nil
	}
	value := arg.ToLiteral().ToInput()
	switch given := value.(type) {
	case string:
		value, err = c.relativePath(given)
	case []any:
		for i, elem := range given {
			if s, ok := elem.(string); ok && err == nil {
				given[i], err = c.relativePath(s)
			}
		}
	}
	if err != nil {
		return err
	}
	c.args[name], err = arg.Decoder().DecodeInput(value)
	return err
}

// relativePath is what an absolute path in the project is from the workspace
// cwd, or from the project's root for withWorkdir. It stays relative because an
// absolute module reference is a path on the host.
func (c *rootedCall) relativePath(given string) (string, error) {
	if !path.IsAbs(given) {
		return given, nil
	}
	loc := c.locate(given)
	if loc.outside {
		return "", fmt.Errorf("%s: %q is outside the project, which is at %s", c.spec.Name, given, c.root())
	}
	if c.spec.Name == "withWorkdir" {
		return loc.path, nil
	}
	rel, err := workspacePathRelativeToCwd(loc.path, c.self.Self().Cwd)
	return explicitClientPath(rel), err
}

func (c *rootedCall) root() string {
	return c.self.Self().ProjectRoot()
}

func (c *rootedCall) locate(pathArg string) rootedPath {
	return locateRootedPath(c.root(), c.self.Self().Cwd, pathArg)
}

// stringArgs returns the values of an argument that is a string or a list.
func (c *rootedCall) stringArgs(name string) (values []string) {
	arg, ok := c.args[name]
	if !ok {
		return nil
	}
	switch value := arg.ToLiteral().ToInput().(type) {
	case string:
		return []string{value}
	case []any:
		for _, elem := range value {
			if s, ok := elem.(string); ok {
				values = append(values, s)
			}
		}
	}
	return values
}

func (c *rootedCall) stringArg(name string) string {
	return strings.Join(c.stringArgs(name), "")
}

func (c *rootedCall) selector() dagql.Selector {
	sel := dagql.Selector{Field: c.spec.Name, View: c.view}
	for _, name := range slices.Sorted(maps.Keys(c.args)) {
		sel.Args = append(sel.Args, dagql.NamedInput{Name: name, Value: c.args[name]})
	}
	return sel
}

// onProject calls the field of the project's workspace. A workspace it
// returns has the receiver's root.
func (c *rootedCall) onProject(ctx context.Context) (dagql.AnyResult, error) {
	if t := c.spec.Type.Type(); t.NamedType != (&core.Workspace{}).Type().NamedType {
		var res dagql.AnyResult
		err := c.srv.Select(ctx, c.project, &res, c.selector())
		return res, err
	}
	var ws dagql.ObjectResult[*core.Workspace]
	// withRoot has no View, so that it works for a caller of any version.
	err := c.srv.Select(ctx, c.project, &ws, c.selector(), dagql.Selector{
		Field: "withRoot", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString(c.root())}},
	})
	return ws, err
}

// outside is the workspace of the files outside the project.
func (c *rootedCall) outside(ctx context.Context) (dagql.ObjectResult[*core.Workspace], error) {
	return core.OutsideWorkspace(ctx, c.srv, c.self.Self())
}

// editOutside returns the receiver with its outside files edited.
func (c *rootedCall) editOutside(ctx context.Context, edits ...dagql.Selector) (inst dagql.ObjectResult[*core.Workspace], _ error) {
	outside, err := c.outside(ctx)
	if err != nil {
		return inst, err
	}
	if err := c.srv.Select(ctx, outside, &outside, edits...); err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, c.srv, c.self.Self().WithOutside(outside))
}

func (s *workspaceSchema) rootedFile(ctx context.Context, c *rootedCall) (dagql.AnyResult, error) {
	loc := c.locate(c.stringArg("path"))
	c.args["path"] = dagql.NewString(loc.abs())
	if !loc.outside {
		return c.onProject(ctx)
	}
	name := c.spec.Name
	if loc.above && name == "directory" {
		var args workspaceDirectoryArgs
		if err := c.spec.Args.Decode(c.args, &args, c.view); err != nil {
			return nil, err
		}
		tree, err := c.filesystem(ctx)
		if err != nil {
			return nil, err
		}
		return s.resolveRootfsFromDirectory(ctx, c.srv, c.self.Self(), tree, loc.path, args.CopyFilter, args.Gitignore)
	}
	outside, err := c.outside(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case name == "directory" || name == "file":
		var res dagql.AnyResult
		err := c.srv.Select(ctx, outside, &res, c.selector())
		return res, err
	case loc.above:
		return nil, fmt.Errorf("%s: cannot change %q: it holds the project, which is at %s", name, loc.abs(), c.root())
	case (name == "withNewDirectory" || name == "withDirectory") && outside.Self().HasMountsUnder(loc.path):
		return c.writeOverMounts(ctx, outside.Self().MountPoints(), loc)
	}
	return c.editOutside(ctx, c.selector())
}

// writeOverMounts writes a directory where mounts beneath the path would hide
// some of it, such as /mnt as a container left it. What it has at a mount point
// is written to the mount.
func (c *rootedCall) writeOverMounts(ctx context.Context, mountPoints []string, at rootedPath) (dagql.AnyResult, error) {
	source, err := c.args["source"].(core.DirectoryID).Load(ctx, c.srv)
	if err != nil {
		return nil, err
	}
	replace := c.spec.Name == "withNewDirectory"
	var mounts []dagql.Selector
	rest := source
	for _, point := range mountPoints {
		rel, ok := strings.CutPrefix(point, at.path+"/")
		if !ok {
			continue
		}
		_, stat, err := core.CallDirStat(ctx, source, rel)
		if errors.Is(err, os.ErrNotExist) && !replace {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: what is written to %q must have what is mounted at %q; use withoutMount to unmount it: %w", c.spec.Name, at.abs(), "/"+point, err)
		}
		field, mount := "file", pathSelector("withMountedFile", "/"+point)
		if stat.IsDir() {
			field, mount = "directory", pathSelector("withMountedDirectory", "/"+point)
		}
		var content dagql.AnyObjectResult
		if err := c.srv.Select(ctx, source, &content, pathSelector(field, rel)); err != nil {
			return nil, err
		}
		id, err := content.ID()
		if err != nil {
			return nil, err
		}
		var mounted dagql.Input = dagql.NewID[*core.File](id)
		if stat.IsDir() {
			mounted = dagql.NewID[*core.Directory](id)
		}
		mount.Args = append(mount.Args, dagql.NamedInput{Name: "source", Value: mounted})
		mounts = append(mounts, mount)
		if err := c.srv.Select(ctx, rest, &rest, pathSelector("withoutDirectory", rel)); err != nil {
			return nil, err
		}
	}
	restID, err := rest.ID()
	if err != nil {
		return nil, err
	}
	c.args["source"] = dagql.NewID[*core.Directory](restID)
	edits := append([]dagql.Selector{c.selector()}, mounts...)
	if replace {
		edits = slices.Insert(edits, 0, pathSelector("withoutMount", at.abs()))
	}
	return c.editOutside(ctx, edits...)
}

func pathSelector(field, p string) dagql.Selector {
	return dagql.Selector{Field: field, Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString(p)}}}
}

// filesystem is the project at its place among the files outside it. It
// shadows what is outside the project there, as a mount does.
func (c *rootedCall) filesystem(ctx context.Context) (tree dagql.ObjectResult[*core.Directory], _ error) {
	outside, err := c.outside(ctx)
	if err != nil {
		return tree, err
	}
	var project dagql.ObjectResult[*core.Directory]
	if err := c.srv.Select(ctx, c.project, &project, pathSelector("directory", "/")); err != nil {
		return tree, err
	}
	projectID, err := project.ID()
	if err != nil {
		return tree, err
	}
	place := pathSelector("withDirectory", c.root())
	place.Args = append(place.Args, dagql.NamedInput{Name: "source", Value: dagql.NewID[*core.Directory](projectID)})
	err = c.srv.Select(ctx, outside, &tree, pathSelector("directory", "/"), pathSelector("withoutDirectory", c.root()), place)
	return tree, err
}

func (c *rootedCall) withoutFiles(ctx context.Context) (dagql.AnyResult, error) {
	var project, outside []string
	for _, p := range c.stringArgs("paths") {
		switch loc := c.locate(p); {
		case loc.above:
			return nil, fmt.Errorf("withoutFiles: cannot remove %q: it holds the project, which is at %s", p, c.root())
		case loc.outside:
			outside = append(outside, loc.abs())
		default:
			project = append(project, loc.abs())
		}
	}
	if len(outside) > 0 {
		c.args["paths"] = dagql.ArrayInput[dagql.String](dagql.NewStringArray(outside...))
		if len(project) == 0 {
			return c.editOutside(ctx, c.selector())
		}
		edited, err := c.outside(ctx)
		if err != nil {
			return nil, err
		}
		if err := c.srv.Select(ctx, edited, &edited, c.selector()); err != nil {
			return nil, err
		}
		if c.project, err = core.WorkspaceWithOutside(ctx, c.srv, c.project, edited); err != nil {
			return nil, err
		}
	}
	c.args["paths"] = dagql.ArrayInput[dagql.String](dagql.NewStringArray(project...))
	return c.onProject(ctx)
}

func (c *rootedCall) findUp(ctx context.Context) (dagql.AnyResult, error) {
	loc := c.locate(c.stringArg("from"))
	c.args["from"] = dagql.NewString(loc.abs())
	from, prefix := c.project, c.root()
	if loc.outside {
		var err error
		if from, err = c.outside(ctx); err != nil {
			return nil, err
		}
		prefix = "/"
	}
	var found dagql.Nullable[dagql.String]
	if err := c.srv.Select(ctx, from, &found, c.selector()); err != nil {
		return nil, err
	}
	if found.Valid {
		found.Value = dagql.NewString(path.Join(prefix, found.Value.String()))
	}
	return dagql.NewResultForCurrentCall(ctx, found)
}

// glob matches a relative pattern against the project, as without a root. An
// absolute one matches the whole filesystem, and gives absolute paths.
func (c *rootedCall) glob(ctx context.Context) (dagql.AnyResult, error) {
	pattern := c.stringArg("pattern")
	if !path.IsAbs(pattern) {
		return c.onProject(ctx)
	}
	pattern = path.Clean(pattern)
	literal := pattern
	if i := strings.IndexAny(pattern, `*?[{\`); i >= 0 {
		literal = pattern[:i]
	}
	var from dagql.AnyObjectResult
	var err error
	prefix := "/"
	switch {
	case strings.HasPrefix(pattern, c.root()+"/"):
		from, prefix = c.project, c.root()+"/"
	case strings.HasPrefix(c.root(), literal):
		// It can match the project's root or what is in there.
		from, err = c.filesystem(ctx)
	default:
		from, err = c.outside(ctx)
	}
	if err != nil {
		return nil, err
	}
	c.args["pattern"] = dagql.NewString(strings.TrimPrefix(pattern, prefix))
	var matches dagql.Array[dagql.String]
	if err := c.srv.Select(ctx, from, &matches, c.selector()); err != nil {
		return nil, err
	}
	for i, match := range matches {
		matches[i] = dagql.String(prefix) + match
	}
	return dagql.NewResultForCurrentCall(ctx, matches)
}

// rootedSearch searches the project, as without a root, and those of the
// requested paths that are outside it. Results there have absolute paths.
func (s *workspaceSchema) rootedSearch(ctx context.Context, c *rootedCall) (dagql.AnyResult, error) {
	var args workspaceSearchArgs
	if err := c.spec.Args.Decode(c.args, &args, c.view); err != nil {
		return nil, err
	}
	var project, outside []string
	wholeProject := len(args.Paths) == 0
	for _, p := range args.Paths {
		// Relative search paths start at the project's root, whatever the cwd.
		loc := locateRootedPath(c.root(), ".", p)
		if loc.outside {
			outside = append(outside, loc.path)
		} else {
			project = append(project, loc.path)
		}
		wholeProject = wholeProject || loc.above || !loc.outside && loc.path == "."
	}
	var results dagql.Array[*core.SearchResult]
	if wholeProject || len(project) > 0 {
		args.Paths = project
		if wholeProject {
			args.Paths = nil
		}
		var err error
		if results, err = s.search(ctx, c.project, args); err != nil {
			return nil, err
		}
	}
	if len(outside) > 0 {
		ws, err := c.outside(ctx)
		if err != nil {
			return nil, err
		}
		args.Paths = outside
		found, err := s.search(ctx, ws, args)
		if err != nil {
			return nil, err
		}
		for _, r := range found {
			r.FilePath = path.Join("/", r.FilePath)
		}
		results = mergeSearchResults(results, found, func(string) bool { return false }, args.Limit)
	}
	return dagql.NewResultForCurrentCall(ctx, results)
}

func (s *workspaceSchema) withRoot(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args struct{ Path string },
) (inst dagql.ObjectResult[*core.Workspace], _ error) {
	if !path.IsAbs(args.Path) {
		return inst, fmt.Errorf("workspace root %q must be an absolute path", args.Path)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	root := path.Clean(args.Path)
	if root == "/" {
		root = ""
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, parent.Self().WithProjectRoot(root))
}

func (s *workspaceSchema) root(_ context.Context, ws *core.Workspace, _ struct{}) (dagql.String, error) {
	return dagql.NewString(path.Join("/", ws.ProjectRoot())), nil
}

// withOutside sets the workspace of the files outside the project. It is how
// a snapshot, a commit, and a conversation that switches repository, carry
// them over.
func (s *workspaceSchema) withOutside(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args struct {
		Source dagql.ID[*core.Workspace]
	},
) (inst dagql.ObjectResult[*core.Workspace], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	source, err := args.Source.Load(ctx, srv)
	if err != nil {
		return inst, err
	}
	if !source.Self().HasContentIdentity() {
		// It would let the workspace read a host outside its checkout.
		return inst, errors.New("files outside the project must be in the engine")
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, parent.Self().WithOutside(source))
}
