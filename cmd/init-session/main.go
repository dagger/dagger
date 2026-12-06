//go:build linux

// Command init-session serves the session attachables of a nested Dagger
// client from inside its container. The injected /.init starts it, mounted at
// distconsts.InitSessionContainerPath, before the user's command when the
// exec is a nested client, alongside the user's command.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/dagger/dagger/engine/client/execsession"
)

func main() {
	if err := execsession.Serve(context.Background(), nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
