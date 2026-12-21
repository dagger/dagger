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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dagger/dagger/cmd/windows-provider/internal/capture"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type provider struct {
	windowsvm.UnimplementedProviderServer
	disk, assets    string
	allowSystem     bool
	shared, private vmSlot
}

// Keep ownership until Cua confirms removal. Never reuse a VM after a
// failed job, an interrupted boot or a failed removal.
type vmSlot struct {
	busy     chan struct{}
	name     string
	retiring bool
}

func newSlot() vmSlot { return vmSlot{busy: make(chan struct{}, 1)} }

func (slot *vmSlot) discard() error {
	if slot.name == "" {
		return nil
	}
	slot.retiring = true
	if err := remove(slot.name); err != nil {
		return fmt.Errorf("remove Windows VM %s before starting another: %w", slot.name, err)
	}
	slot.name = ""
	slot.retiring = false
	return nil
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
	if err := os.Chmod(*socket, 0600); err != nil {
		l.Close()
		log.Fatal(err)
	}
	defer l.Close()
	p := &provider{disk: *disk, assets: *assets, allowSystem: *allow, shared: newSlot(), private: newSlot()}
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
	if err := errors.Join(p.shared.discard(), p.private.discard()); err != nil {
		log.Print(err)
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
		if cmd.TimeoutSeconds < 0 || cmd.TimeoutSeconds > 7200 {
			return false, status.Error(codes.InvalidArgument, "Windows timeout must be between 0 and 7200 seconds")
		}
		if cmd.System && !p.allowSystem {
			return false, status.Error(codes.PermissionDenied, "the Windows provider does not allow system commands")
		}
		if err := validateListeners(cmd); err != nil {
			return false, err
		}
		private = private || cmd.System || liveCommand(cmd)
	}
	return private, nil
}

func (p *provider) Execute(ctx context.Context, plan *windowsvm.Plan) (result *windowsvm.Result, err error) {
	if plan.GetExportWorkspace() {
		return nil, errors.New("use Run for Windows file transfer")
	}
	return p.execute(ctx, plan, "", nil)
}
func (p *provider) execute(ctx context.Context, plan *windowsvm.Plan, transfer string, stream windowsvm.Provider_RunServer) (result *windowsvm.Result, err error) {
	private, err := p.placement(plan)
	if err != nil {
		return nil, err
	}
	limit := 3 * time.Minute
	for _, c := range plan.Commands {
		seconds := c.TimeoutSeconds
		if seconds == 0 {
			seconds = 1800
		}
		limit += time.Duration(seconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, min(limit, 24*time.Hour))
	defer cancel()
	slot := &p.shared
	if private {
		slot = &p.private
	}
	select {
	case slot.busy <- struct{}{}:
		defer func() { <-slot.busy }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if slot.retiring {
		if err := slot.discard(); err != nil {
			return nil, err
		}
	}
	defer func() {
		if private || err != nil || ctx.Err() != nil {
			err = errors.Join(err, slot.discard())
		}
	}()
	if slot.name == "" {
		slot.name = "win-" + strings.ToLower(rand.Text()[:14])
		if err := p.boot(ctx, slot.name); err != nil {
			return nil, err
		}
	}
	vm := slot.name
	log.Printf("execute vm=%s private=%t commands=%d", vm, private, len(plan.Commands))
	for _, cmd := range plan.Commands {
		if cmd.NestedClientId != "" {
			if _, err := cua(ctx, "cp", "--local", filepath.Join(p.assets, "dagger.exe"), vm+`:C:\dgvm\dagger.exe`); err != nil {
				return nil, fmt.Errorf("install the nested Windows CLI: %w", err)
			}
			break
		}
	}
	return run(ctx, vm, &windowsvm.Plan{Exclusive: private, Commands: plan.Commands, ExportWorkspace: plan.ExportWorkspace, WindowsVersion: plan.WindowsVersion}, transfer, stream)
}

func cua(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "cua", append([]string{"sb"}, args...)...)
	// The guest returns standard output as Base64 with a short prefix.
	out := capture.New(2 * capture.MaxOutput)
	stderr := capture.New(2048)
	cmd.Stdout, cmd.Stderr = out, stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("cua %s: %w: %s", args[0], err, stderr.String())
	}
	if out.Overflow {
		return "", errors.New("the Cua response exceeded 2 MiB")
	}
	return strings.TrimSpace(out.String()), nil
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
			return fmt.Errorf("the Windows guest agent did not start: %w", ready.Err())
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

func run(ctx context.Context, vm string, plan *windowsvm.Plan, transfer string, stream windowsvm.Provider_RunServer) (*windowsvm.Result, error) {
	job := "dg" + strings.ToLower(rand.Text()[:12])
	path := `C:\dgvm\` + job
	if _, err := guest(ctx, vm, `powershell.exe -NoProfile -NonInteractive -File C:\dgvm\run.ps1 `+job+" -Prepare"); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "win-plan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	stage := func(name string, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, payload, 0600); err != nil {
			return err
		}
		_, err = cua(ctx, "cp", "--local", file, vm+":"+path+`\`+name)
		return err
	}
	if err := stage("plan.json", plan); err != nil {
		return nil, err
	}
	for i, c := range plan.Commands {
		// The full plan stays private to the elevated supervisor. The standard
		// account gets read access only to the inputs for its current step.
		if err := stage(strconv.Itoa(i)+".json", c); err != nil {
			return nil, err
		}
		if !c.Overlay {
			continue
		}
		if transfer == "" {
			return nil, errors.New("missing Windows input")
		}
		name := strconv.Itoa(i) + ".tar"
		if _, err := cua(ctx, "cp", "--local", filepath.Join(transfer, name), vm+":"+path+`\`+name); err != nil {
			return nil, err
		}
	}
	raw, err := runWithBridge(ctx, vm, plan, stream, func(ctx context.Context) (string, error) {
		deadline, _ := ctx.Deadline()
		return cua(ctx, "exec", "--local", "--timeout", strconv.Itoa(max(1, int(time.Until(deadline).Seconds()))), vm, `powershell.exe -NoProfile -NonInteractive -File C:\dgvm\run.ps1 `+job)
	})
	if err != nil {
		return nil, err
	}
	if plan.ExportWorkspace {
		if _, err := cua(ctx, "cp", "--local", vm+":"+path+`\result\output.tar`, filepath.Join(transfer, "output.tar")); err != nil {
			return nil, fmt.Errorf("copy Windows workspace: %w", err)
		}
		if _, err := guest(ctx, vm, `cmd.exe /c rmdir /s /q `+path); err != nil {
			return nil, err
		}
	}
	if plan.Commands[len(plan.Commands)-1].Terminal {
		// ConPTY already delivered the output on the interactive stream.
		return &windowsvm.Result{}, nil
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
