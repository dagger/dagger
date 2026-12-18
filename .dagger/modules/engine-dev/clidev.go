package main

import "dagger/engine-dev/internal/dagger"

// A source passed to cli-dev skips its +ignore: the engine applies it only
// when it resolves the default itself. This copies cli-dev New's source
// pragma (.dagger/modules/cli-dev/main.go); keep it in sync.
var cliDevSourceIgnore = []string{
	"*",
	".*",
	"!cmd/dagger/*",
	"!internal/cmd/dagger/**",
	"!**/go.sum",
	"!**/go.mod",
	"!**/*.go",
	"!**/VERSION",
	"!vendor/**/*",
	"!**.graphql",
	"!.changes",
	"!LICENSE",
	"!install.sh",
	"!install.ps1",
	"!**/*.sql",
	"!core/prompts/*.md",
	"!core/sdk/sdkmeta/sdks.json",
	"!engine/session/mac/worker/**",
	"!engine/macexec/*.pl",
}

// The engine's source as cli-dev takes it: what a CLI of this source is built
// from. A CLI is built from it, rather than from cli-dev's default path, so
// that a check that builds one holds the source.
func (dev *EngineDev) CLISource() *dagger.Directory {
	return dev.Source.Filter(dagger.DirectoryFilterOpts{Exclude: cliDevSourceIgnore})
}
