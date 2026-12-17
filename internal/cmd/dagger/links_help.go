package daggercmd

import "github.com/spf13/cobra"

var linksHelpCmd = &cobra.Command{
	Use:   "links",
	Short: "How to select artifacts with DAG links",
	Long: `A DAG link selects artifacts. A relative link uses the current workspace.
An absolute link specifies a workspace and revision.

SETTINGS
  Use dagger list -a -f link to find a link to one artifact, such as
  'dag://#Provider.image'. Older path links still work. Update shared
  settings after all readers use beta.33 or later. For a pinned link,
  use --absolute and keep the original workspace and revision.

FILTERS
  dag://go/test                              Relative path
  dag://github.com/acme/project@main:go/test  Absolute path
  dag+check://go/test                        Filter by artifact type

MATRICES
    dagger check GolangTest.test       One matrix from 'dagger check -l'
    dagger check GolangTest            All checks on GolangTest
    dagger check 'Golang*'             Names that start with Golang
    dagger check '*.test'              Names that end in .test

  Use 'dagger check -la' to see rows. Use 'dagger check MATRIX --help'
  to see collection flags. Quote patterns so the shell passes them unchanged.

SELECTION
  A path selects that artifact and its children. Several links select their
  combined results. With no link, commands use their default selection.

  Use dag://Docs or 'dag://*.test' to match a path that looks like a
  type or matrix pattern. Short paths such as go/test and go:test still work.

  Path patterns accept wildcards: * matches within a path segment, and **
  matches across segments. Quote links with wildcards or query parameters.

  --skip excludes checks by matrix, type, glob or DAG link. A workspace
  prefix on a skip link does not change the selected workspace.

DIMENSIONS
  Query parameters select dimension keys:
    'dag://go/modules/test?go-module=./app&go-module=./lib'

  Select a module with --module=go, equivalent to 'dag://?module=go'.
  Select one Go module or all checks that belong to a Go module.
    dagger check GolangTest.test --golang-module=./app
    dagger check --golang-modules

  Repeated keys in one dimension select alternatives. Different dimensions
  must all match. Named flags, such as --go-module=./app, apply to all links.
  Use 'dagger list --help' to find collection commands that list available keys.
`,
}

func init() {
	rootCmd.AddCommand(linksHelpCmd)
}
