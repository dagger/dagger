//go:build linux

// Command git-view-sh is the "sh" of the filesystem view that the engine runs
// Git in on a client's tree (see util/gitutil, Confiner).
//
// Git starts the programs that a repository's configuration, attributes and
// hooks name by running "sh -c". The view has no general shell, so none of
// them can start. The one thing Git needs a shell for is to start
// git-upload-pack when it fetches from or lists a repository on the same
// machine, so this program starts that and refuses everything else.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// uploadPack is where the view has git-upload-pack.
const uploadPack = "/usr/libexec/git-core/git-upload-pack"

func main() {
	path, err := uploadPackPath(os.Args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sh: %v\n", err)
		os.Exit(127)
	}
	err = syscall.Exec(uploadPack, []string{"git-upload-pack", path}, os.Environ())
	fmt.Fprintf(os.Stderr, "sh: exec %s: %v\n", uploadPack, err)
	os.Exit(127)
}

// uploadPackPath is the repository path of an invocation Git makes to start
// git-upload-pack: "sh -c COMMAND" or "sh -c COMMAND COMMAND", where COMMAND is
// "git-upload-pack " and the path quoted as Git's sq_quote_buf quotes it. It
// fails for every other invocation.
func uploadPackPath(argv []string) (string, error) {
	if len(argv) != 3 && len(argv) != 4 {
		return "", errors.New("only git-upload-pack runs in this view")
	}
	if argv[1] != "-c" || (len(argv) == 4 && argv[3] != argv[2]) {
		return "", errors.New("only git-upload-pack runs in this view")
	}
	quoted, ok := strings.CutPrefix(argv[2], "git-upload-pack ")
	if !ok {
		return "", errors.New("only git-upload-pack runs in this view")
	}
	path, ok := unquote(quoted)
	if !ok {
		return "", errors.New("only git-upload-pack runs in this view")
	}
	return path, nil
}

// unquote is the string that Git's sq_quote_buf made s from: single-quoted
// runs, with each ' or ! between them as a backslash and the character.
func unquote(s string) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '\'' {
			return "", false
		}
		end := strings.IndexByte(s[i+1:], '\'')
		if end < 0 {
			return "", false
		}
		out.WriteString(s[i+1 : i+1+end])
		i += end + 2
		if i == len(s) {
			return out.String(), true
		}
		if s[i] != '\\' || i+1 >= len(s) || (s[i+1] != '\'' && s[i+1] != '!') {
			return "", false
		}
		out.WriteByte(s[i+1])
		i += 2
	}
	return "", false
}
