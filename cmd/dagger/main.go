package main

import (
	"fmt"
	"os"

	"github.com/dagger/dagger/engine/session/mac"
	daggercmd "github.com/dagger/dagger/internal/cmd/dagger"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "internal-cua-gateway" {
		if err := mac.ConfigureCUAGateway(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	daggercmd.Main()
}
