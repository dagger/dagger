package mac

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

//go:generate protoc --go_out=paths=source_relative:. cua_transport.proto

const (
	cuaDaemonRPC  = "/cua.daemon.v1.DaemonService/"
	cuaRuntimeRPC = "/cua.daemon.v1.RuntimeService/"
	cuaSandboxRPC = "/cua.daemon.v1.SandboxService/"
)

type cuaTransport struct {
	conn      *grpc.ClientConn
	pid       int
	stateDir  string
	lumeReady atomic.Bool
}

type cuaSandbox struct {
	Name, ID, Image, Runtime, Location string
	State                              int32
	Endpoints, ProviderDetails         map[string]string
}

func dialCua(socket, stateDir string) (*cuaTransport, error) {
	conn, err := grpc.NewClient("passthrough:///cua",
		grpc.WithNoProxy(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return macVMError(invoke(ctx, method, req, reply, conn, opts...))
		}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}),
	)
	if err != nil {
		return nil, macVMError(err)
	}
	return &cuaTransport{conn: conn, stateDir: stateDir}, nil
}

func (t *cuaTransport) daemonInfo(ctx context.Context) (*CuaRPCDaemonInfo, error) {
	var info CuaRPCDaemonInfo
	return &info, t.conn.Invoke(ctx, cuaDaemonRPC+"GetInfo", &emptypb.Empty{}, &info)
}

func (t *cuaTransport) checkRuntime(ctx context.Context) (rerr error) {
	ctx, span := startSpan(ctx, "Check Mac VM runtime")
	defer endSpan(span, &rerr)

	// Setup(lume) invokes the system installer on a fresh host in v0.31.13.
	// Its dry run validates the host. CreateSandboxStream installs Cua's
	// private, pinned and signature-checked Lume and reports its progress.
	var response CuaRPCSetupResponse
	request := &CuaRPCSetupRequest{Components: []string{"lume"}, DryRun: true}
	if err := t.conn.Invoke(ctx, cuaRuntimeRPC+"Setup", request, &response); err != nil {
		return err
	}
	for _, step := range response.Steps {
		if step.Name == "lume" {
			switch step.Status {
			case 1, 2: // CHECK_STATUS_OK, CHECK_STATUS_INSTALLABLE
				t.lumeReady.Store(step.Status == 1)
				span.AddEvent("Lume setup", trace.WithAttributes(attribute.String("detail", macVMMessage(step.Detail))))
				return nil
			default:
				return status.Errorf(codes.FailedPrecondition, "cannot set up Lume for the Mac VM runtime: %s", macVMMessage(step.Detail))
			}
		}
	}
	return errors.New("the Mac VM runtime did not return a Lume setup step")
}

func (t *cuaTransport) CreateSandbox(ctx context.Context, name, image string, ports []uint32, cpus uint32, memoryMiB uint64) (_ cuaSandbox, rerr error) {
	// Report runtime progress on the caller's VM boot span.
	span := trace.SpanFromContext(ctx)
	defer sanitizeMacVMError(&rerr)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if !t.lumeReady.Load() {
		// Different images can share this daemon. In the pinned version, two
		// first creates can both try to start Lume on the same port.
		lock, err := lockCua(ctx, filepath.Join(t.stateDir, "lume-start.lock"))
		if err != nil {
			return cuaSandbox{}, err
		}
		if err := t.checkRuntime(ctx); err != nil {
			return cuaSandbox{}, errors.Join(err, lock.Close())
		}
		if t.lumeReady.Load() {
			if err := lock.Close(); err != nil {
				return cuaSandbox{}, err
			}
		} else {
			defer func() { rerr = errors.Join(rerr, lock.Close()) }()
		}
	}

	// A macOS VM starts with no host display in Lume. The Cua headless
	// field would add VM environment changes via the image's SSH user.
	request := &CuaRPCCreateStreamRequest{Create: &CuaRPCCreateRequest{
		Name: name, Image: image, Os: "macos", Location: "local", Kind: "vm", Runtime: "lume",
		Ports: ports, Cpus: cpus, MemoryMb: memoryMiB,
	}}
	stream, err := startCuaStream(ctx, t.conn, cuaSandboxRPC+"CreateSandboxStream", request)
	if err != nil {
		return cuaSandbox{}, err
	}
	var sandbox *CuaRPCSandbox
	var lastPhase string
	var lastProgress time.Time
	var download *snapshots.ProgressTracker
	var downloadPhase string
	var downloadTotal uint64
	var terminalDownload terminalImageDownload
	defer func() {
		if download != nil {
			download.Finish()
		}
	}()
	for {
		var response CuaRPCCreateStreamResponse
		err := stream.RecvMsg(&response)
		if errors.Is(err, io.EOF) {
			result, err := unpackCuaSandbox(name, sandbox)
			if err == nil {
				t.lumeReady.Store(true)
			}
			return result, err
		}
		if err != nil {
			return cuaSandbox{}, err
		}
		if result := response.Result; result != nil {
			sandbox = result.Sandbox
		}
		progress := response.Progress
		if progress == nil {
			continue
		}
		terminalDownload.update(ctx, progress)
		if download != nil && (progress.Phase != downloadPhase || (progress.BytesTotal != 0 && progress.BytesTotal != downloadTotal)) {
			download.Finish()
			download = nil
		}
		if progress.BytesDone != 0 || progress.BytesTotal != 0 {
			if download == nil {
				downloadPhase, downloadTotal = progress.Phase, progress.BytesTotal
				download = snapshots.NewProgressTracker(ctx, macVMMessage(downloadPhase), int64(downloadTotal), "bytes")
			}
			download.Update(int64(progress.BytesDone))
		}
		if progress.Phase != lastPhase || time.Since(lastProgress) >= 10*time.Second {
			span.AddEvent("Mac VM progress", trace.WithAttributes(
				attribute.String("phase", macVMMessage(progress.Phase)),
				attribute.Float64("fraction", progress.Fraction),
				attribute.Int64("bytes_downloaded", int64(progress.BytesDone)),
				attribute.Int64("bytes_total", int64(progress.BytesTotal)),
			))
			lastPhase, lastProgress = progress.Phase, time.Now()
		}
	}
}

func (t *cuaTransport) DeleteSandbox(ctx context.Context, name string) error {
	return t.conn.Invoke(ctx, cuaSandboxRPC+"DeleteSandbox", &CuaRPCSandboxRequest{Name: name}, &emptypb.Empty{})
}

func (t *cuaTransport) CancelCreateSandbox(ctx context.Context, name string) error {
	return t.conn.Invoke(ctx, cuaSandboxRPC+"CancelCreateSandbox", &CuaRPCSandboxRequest{Name: name}, &emptypb.Empty{})
}

func unpackCuaSandbox(name string, sandbox *CuaRPCSandbox) (cuaSandbox, error) {
	if sandbox == nil || sandbox.Name != name || sandbox.Id != "local:"+name {
		return cuaSandbox{}, errors.New("the Mac VM runtime did not return the requested local VM")
	}
	return cuaSandbox{
		Name: sandbox.Name, ID: sandbox.Id, State: sandbox.State, Image: sandbox.Image,
		Runtime: sandbox.Runtime, Location: sandbox.Location, Endpoints: sandbox.Endpoints,
		ProviderDetails: sandbox.ProviderDetails,
	}, nil
}

func startCuaStream(ctx context.Context, conn *grpc.ClientConn, method string, request proto.Message) (grpc.ClientStream, error) {
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, method)
	if err != nil {
		return nil, err
	}
	if err := stream.SendMsg(request); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := stream.CloseSend(); err != nil {
		return nil, err
	}
	return stream, nil
}
