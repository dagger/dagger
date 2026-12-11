package mac

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
)

// A remote provider runs in the Darwin CLI on its VM host. Keep one file
// descriptor so a concurrent CLI upgrade cannot change the bytes staged in
// the VM after the engine resolved the base identity.
var nestedCLI = sync.OnceValues(func() (*guestCLI, error) {
	name, err := os.Executable()
	if err != nil {
		return nil, err
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		file.Close()
		return nil, err
	}
	return &guestCLI{file: file, size: size, digest: fmt.Sprintf("%x", hash.Sum(nil))}, nil
})

type guestCLI struct {
	file   *os.File
	size   int64
	digest string
}

func (g *guest) stageNestedCLI(ctx context.Context) (rerr error) {
	ctx, span := startSpan(ctx, "Stage CLI in Mac VM")
	defer endSpan(span, &rerr)
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("the Mac VM host must run the Darwin Dagger CLI to supply the VM CLI")
	}
	cli, err := nestedCLI()
	if err != nil {
		return fmt.Errorf("open VM host CLI: %w", err)
	}
	dir := quote(g.dir + "/nested-bin")
	if g.sharedContainer != nil && g.sharedContainer.workerSlot != "" {
		// This VM already has the same verified CLI that runs its worker.
		_, err := g.runOnLease(ctx, "umask 077; mkdir "+dir+" && ln -s "+quote(sharedContainerWorkerDir+"/dagger")+" "+dir+"/dagger", nil)
		return err
	}
	// Do not put the CLI in either the workspace or the machine snapshot.
	// The provider deletes the private lease directory before capture.
	script := "set -eu\numask 077\nmkdir " + dir + "\ncd " + dir + "\ncat > dagger\nchmod 0500 dagger"
	if _, err := g.runOnLease(ctx, script, io.NewSectionReader(cli.file, 0, cli.size)); err != nil {
		return fmt.Errorf("stage CLI in Mac VM: %w", err)
	}
	return nil
}
