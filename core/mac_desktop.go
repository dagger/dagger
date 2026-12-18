package core

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/opencontainers/go-digest"
)

const macDesktopPort = 5900

// Start the desktop lease before the reverse tunnel. The provider exposes
// only the VM's screen-sharing port on the CLI's loopback interface.
func (svc *Service) startMacDesktop(ctx context.Context, running *RunningService, dig digest.Digest, opts ServiceStartOpts) (rerr error) {
	q, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	md, err := q.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return err
	}
	machine := svc.MacDesktop
	var workspace *macexec.WorkspaceInput
	var workspaceRoot string
	if container := svc.MacDesktopContainer.Self(); container != nil {
		if err := EvaluateMacContainer(ctx, container); err != nil {
			return err
		}
		machine, err = MacContainerMachine(ctx, container)
		if err != nil {
			return err
		}
		workspace, err = packMacWorkspace(ctx, container.Workspace)
		if err != nil {
			return err
		}
		defer func() {
			if workspace != nil {
				rerr = errors.Join(rerr, workspace.Close())
			}
		}()
		workspaceRoot = container.Root
	}
	if machine.Provider.Self() != nil {
		return errors.New("Mac desktop requires the default client provider")
	}
	resolved, err := resolveMacState(ctx, machine)
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, resolved.close()) }()
	if err := resolved.stageCopies(ctx); err != nil {
		return err
	}
	c, state := resolved.client, resolved.lease
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	startup := context.AfterFunc(ctx, cancel)
	defer func() {
		startup()
		if rerr != nil {
			cancel()
		}
	}()
	stream, err := c.Desktop(life)
	if err != nil {
		return err
	}
	if err = stream.Send(&mac.DesktopRequest{
		Environment: state.Environment, State: state.State, Replay: state.Replay, Affinity: svc.MacDesktopAffinity,
		WorkspaceRoot: workspaceRoot,
	}); err != nil {
		return err
	}
	if workspace != nil {
		err := sendMacDesktopArchive(stream, workspace)
		err = errors.Join(err, workspace.Close())
		workspace = nil
		if err != nil {
			return fmt.Errorf("send Mac desktop workspace: %w", err)
		}
	}
	ready, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("start Mac desktop: %w", err)
	}
	if ready.Port < 1 || ready.Port > 65535 {
		return fmt.Errorf("invalid Mac desktop port %d", ready.Port)
	}
	proxy := Service{CustomHostname: svc.CustomHostname, HostSockets: []*Socket{{
		Kind: SocketKindHostIP, SourceClientID: md.ClientID,
		URLVal:         fmt.Sprintf("tcp://127.0.0.1:%d", ready.Port),
		PortForwardVal: PortForward{Frontend: new(macDesktopPort), Backend: int(ready.Port), Protocol: NetworkProtocolTCP},
	}}}
	if err = proxy.startReverseTunnel(ctx, running, dig, opts); err != nil {
		return err
	}
	stopTunnel, waitTunnel := running.Stop, running.Wait
	// Keep one reader on the control stream. It also detects provider loss
	// while the desktop service has no connected viewers.
	released := make(chan struct{})
	var releaseErr error
	go func() {
		_, releaseErr = stream.Recv()
		if errors.Is(releaseErr, io.EOF) {
			releaseErr = nil
		}
		close(released)
		_ = stopTunnel(context.Background(), true)
	}()
	var closeSend sync.Once
	release := func(wait context.Context) error {
		closeSend.Do(func() { _ = stream.CloseSend() })
		select {
		case <-released:
			cancel()
			return releaseErr
		case <-wait.Done():
			cancel()
			return wait.Err()
		}
	}
	running.Stop = func(stopCtx context.Context, force bool) error {
		err := stopTunnel(stopCtx, force)
		bounded, done := context.WithTimeout(stopCtx, 3*time.Minute)
		defer done()
		return errors.Join(err, release(bounded))
	}
	running.Wait = func(waitCtx context.Context) error {
		err := waitTunnel(waitCtx)
		if waitCtx.Err() != nil {
			return err
		}
		return errors.Join(err, release(waitCtx))
	}
	return nil
}

type macDesktopArchiveWriter struct {
	stream mac.Machines_DesktopClient
}

func (writer macDesktopArchiveWriter) Write(data []byte) (int, error) {
	if err := writer.stream.Send(&mac.DesktopRequest{Archive: data}); err != nil {
		return 0, err
	}
	return len(data), nil
}

func sendMacDesktopArchive(stream mac.Machines_DesktopClient, workspace *macexec.WorkspaceInput) error {
	buffer := bufio.NewWriterSize(macDesktopArchiveWriter{stream}, 32*1024)
	if err := workspace.WriteArchive(buffer); err != nil {
		return err
	}
	if err := buffer.Flush(); err != nil {
		return err
	}
	return stream.Send(&mac.DesktopRequest{ArchiveEnd: true})
}
