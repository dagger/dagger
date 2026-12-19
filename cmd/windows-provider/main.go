// Experimental provider for trusted builds. Run only in an offline container.
// A single standard-user VM can serve successive jobs. Private VMs never
// enter that pool, even after an error.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dagger/dagger/engine/session/windowsvm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type provider struct {
	windowsvm.UnimplementedProviderServer
	disk, assets string
	allowSystem  bool
	shared       string
	// Serialize work in each lane. A private command can run alongside a shared one.
	sharedLane, privateLane chan struct{}
}

func main() {
	disk := flag.String("disk", "/base.qcow2", "read-only Windows disk")
	socket := flag.String("socket", "/run/provider/windows.sock", "private Unix socket")
	assets := flag.String("assets", "/opt/windows", "directory with step.exe, status.ps1 and run.ps1")
	allow := flag.Bool("allow-system", false, "allow administrator commands on disposable private VMs")
	flag.Parse()
	if _, err := os.Stat("/.dockerenv"); err != nil {
		log.Fatal("use Docker with --network none")
	}
	ifaces, err := net.Interfaces()
	if err != nil || len(ifaces) != 1 || ifaces[0].Flags&net.FlagLoopback == 0 {
		log.Fatal("use --network none")
	}
	if _, err := os.Stat(*disk); err != nil {
		log.Fatal(err)
	}
	if err := os.Setenv("CUA_SECURE_DEFAULT", "0"); err != nil {
		log.Fatal(err)
	}
	l, err := net.Listen("unix", *socket)
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	if err := os.Chmod(*socket, 0600); err != nil {
		log.Fatal(err)
	}
	p := &provider{disk: *disk, assets: *assets, allowSystem: *allow, sharedLane: make(chan struct{}, 1), privateLane: make(chan struct{}, 1)}
	s := grpc.NewServer(grpc.WaitForHandlers(true))
	windowsvm.RegisterProviderServer(s, p)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() { <-ctx.Done(); s.Stop() }()
	log.Print("Windows provider ready")
	if err := s.Serve(l); err != nil {
		log.Print(err)
	}
	s.Stop()
	if p.shared != "" {
		if err := remove(p.shared); err != nil {
			log.Print(err)
		}
	}
}

// Check placement again at the VM host. A client may call the socket directly.
func (p *provider) placement(plan *windowsvm.Plan) (bool, error) {
	if len(plan.GetCommands()) == 0 {
		return false, status.Error(codes.InvalidArgument, "empty Windows command sequence")
	}
	private := plan.Exclusive
	for _, cmd := range plan.Commands {
		if len(cmd.GetArgs()) == 0 || cmd.Args[0] == "" {
			return false, status.Error(codes.InvalidArgument, "missing executable")
		}
		if cmd.System && !p.allowSystem {
			return false, status.Error(codes.PermissionDenied, "the Windows provider does not allow system commands")
		}
		private = private || cmd.System
	}
	return private, nil
}

func (p *provider) Execute(ctx context.Context, plan *windowsvm.Plan) (result *windowsvm.Result, err error) {
	private, err := p.placement(plan)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	lane := p.sharedLane
	if private {
		lane = p.privateLane
	}
	select {
	case lane <- struct{}{}:
		defer func() { <-lane }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var vm string
	if !private {
		vm = p.shared
	}
	if vm == "" {
		vm = "win-" + strings.ToLower(rand.Text()[:14])
		if err := p.boot(ctx, vm); err != nil {
			return nil, errors.Join(err, remove(vm))
		}
		if !private {
			p.shared = vm
		}
	}
	defer func() {
		if private || err != nil || ctx.Err() != nil {
			if !private {
				p.shared = ""
			}
			err = errors.Join(err, remove(vm))
		}
	}()
	log.Printf("execute vm=%s private=%t commands=%d", vm, private, len(plan.Commands))
	return run(ctx, vm, &windowsvm.Plan{Exclusive: private, Commands: plan.Commands})
}

func cua(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "cua", append([]string{"sb"}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("cua %s: %w: %.2048s", args[0], err, stderr.String())
	}
	return strings.TrimSpace(string(out)), nil
}

func guest(ctx context.Context, vm, cmd string) (string, error) {
	return cua(ctx, "exec", "--local", "--timeout", "240", vm, cmd)
}

func (p *provider) boot(ctx context.Context, vm string) error {
	if _, err := cua(ctx, "create", p.disk, "--on", "local", "--name", vm, "--kind", "vm", "--runtime", "qemu"); err != nil {
		return err
	}
	ready, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		if _, err := guest(ready, vm, "cmd.exe /c ver"); err == nil {
			break
		}
		select {
		case <-ready.Done():
			return fmt.Errorf("Windows guest agent did not start: %w", ready.Err())
		case <-time.After(2 * time.Second):
		}
	}
	if _, err := guest(ctx, vm, `cmd.exe /c mkdir C:\dgvm`); err != nil {
		return err
	}
	for _, file := range []string{"status.ps1", "run.ps1", "step.exe"} {
		if _, err := cua(ctx, "cp", "--local", filepath.Join(p.assets, file), vm+`:C:\dgvm\`+file); err != nil {
			return err
		}
	}
	report, err := guest(ctx, vm, `powershell.exe -NoProfile -NonInteractive -File C:\dgvm\status.ps1`)
	if err != nil {
		return fmt.Errorf("check Windows activation: %w", err)
	}
	log.Print(report)
	return nil
}

func remove(vm string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := cua(ctx, "rm", "--local", "--force", vm)
	if err == nil {
		log.Printf("release vm=%s", vm)
	}
	return err
}

func run(ctx context.Context, vm string, plan *windowsvm.Plan) (*windowsvm.Result, error) {
	job := "dg" + strings.ToLower(rand.Text()[:12])
	path := `C:\dgvm\` + job
	if _, err := guest(ctx, vm, "cmd.exe /c mkdir "+path); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "win-plan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	payload, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(file, payload, 0600); err != nil {
		return nil, err
	}
	if _, err := cua(ctx, "cp", "--local", file, vm+":"+path+`\plan.json`); err != nil {
		return nil, err
	}
	raw, err := guest(ctx, vm, `powershell.exe -NoProfile -NonInteractive -File C:\dgvm\run.ps1 `+job)
	if err != nil {
		return nil, err
	}
	encoded, ok := strings.CutPrefix(raw, "result=")
	if !ok {
		return nil, errors.New("missing Windows command result")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	return &windowsvm.Result{Stdout: data}, nil
}
