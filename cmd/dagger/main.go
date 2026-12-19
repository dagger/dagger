package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/client/execsession"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/slog"
	daggercmd "github.com/dagger/dagger/internal/cmd/dagger"
	telemetry "github.com/dagger/otel-go"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "internal-mac-session" || os.Args[1] == "internal-vm-session") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
		defer stop()
		ctx = telemetry.Propagator.Extract(ctx, telemetry.NewEnvCarrier(true))
		if err := execsession.Serve(ctx, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "internal-mac-status" {
		if err := mac.WriteVMHostInventory(context.Background(), os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if (len(os.Args) == 4 && os.Args[1] == "internal-mac-worker-gate") ||
		(len(os.Args) == 3 && os.Args[1] == "internal-mac-worker-ready") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		var err error
		if os.Args[1] == "internal-mac-worker-gate" {
			err = mac.RunSharedMacWorkerGate(ctx, os.Args[2], os.Args[3])
		} else {
			err = mac.WaitForSharedMacWorker(ctx, os.Args[2])
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "internal-mac-provider" {
		// A lost SSH connection can close stdout before stdin. Release the VMs
		// even if the next provider response hits a broken pipe.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGPIPE)
		defer stop()
		if err := mac.ServeVMHost(ctx, client.GetHostStableID(slog.Default()), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "internal-cua-gateway" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := mac.RunCUAGateway(ctx, os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "internal-cua-gateway" {
		if err := mac.ConfigureCUAGateway(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	daggercmd.Main()
}
