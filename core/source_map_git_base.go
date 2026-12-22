package core

import (
	"fmt"
	"strings"
)

// SourceMapGitBase is the repository and the commit that the links of the
// module Module's source maps point into.
//
// A source map names its module, file, line and column and nothing else, so
// that a module's definitions and the schema's digest are the same at every
// commit of the module. A link names the commit, so it is added when a schema
// is written as JSON for a reader that follows links, from the bases that the
// writer is given (see SchemaBuilder.SchemaIntrospectionJSONFileForClient).
type SourceMapGitBase struct {
	Module      string
	HTMLRepoURL string
	Commit      string
}

// String is the base as one argument of the call that writes the schema JSON:
// the module, the repository URL and the commit, separated by tabs, which none
// of them holds.
func (b SourceMapGitBase) String() string {
	return b.Module + "\t" + b.HTMLRepoURL + "\t" + b.Commit
}

// ParseSourceMapGitBase reads a base from the form String writes. It accepts
// nothing else, so that a malformed argument fails and is not read as other
// values.
func ParseSourceMapGitBase(s string) (SourceMapGitBase, error) {
	fields := strings.Split(s, "\t")
	if len(fields) != 3 || fields[0] == "" {
		return SourceMapGitBase{}, fmt.Errorf("invalid source map git base %q: want a module name, a repository URL and a commit, separated by tabs", s)
	}
	return SourceMapGitBase{Module: fields[0], HTMLRepoURL: fields[1], Commit: fields[2]}, nil
}

// Link is the link to a file of the repository at the base's commit, as
// GitModuleSource.Link makes it.
func (b SourceMapGitBase) Link(filename string, line, column int) (string, error) {
	return GitModuleSource{HTMLRepoURL: b.HTMLRepoURL, Commit: b.Commit}.Link(filename, line, column)
}
