//go:build darwin

package mac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const sharedRunnerRPC = "/buildbarn.runner.Runner/"

type sharedWorkerGate struct {
	root, state string
	scheduler   *grpc.ClientConn
	mu          sync.Mutex
	slots       [sharedWorkerSlots]*sharedWorkerLease
	accounts    [sharedWorkerSlots]sharedWorkerAccountInfo
	revoked     map[string]struct{}
	failed      bool
}

type sharedWorkerLease struct {
	gate                         *sharedWorkerGate
	id, user, dir, slot, backend string
	leaseDir, workspace, keyPath string
	homeLink                     string
	ownedDirs                    [2]string
	uid, gid                     int
	ctx                          context.Context
	cancel                       context.CancelFunc

	controlMu  sync.Mutex
	runner     *exec.Cmd
	runnerDone chan struct{}
	released   bool
	drained    bool

	mu            sync.Mutex
	closing       bool
	ready         bool
	actionDir     string
	grantedSearch bool
}

func (g *sharedWorkerGate) slotDir(slot string) string { return filepath.Join(g.root, slot) }
func (l *sharedWorkerLease) buildDir() string          { return filepath.Join(l.gate.slotDir(l.slot), "build") }

// Raw frames preserve unknown fields in the pinned Buildbarn runner protocol.
type sharedWorkerCodec struct{}

func (sharedWorkerCodec) Name() string { return "proto" }
func (sharedWorkerCodec) Marshal(v any) ([]byte, error) {
	if frame, ok := v.(*[]byte); ok {
		return *frame, nil
	}
	return proto.Marshal(v.(proto.Message))
}
func (sharedWorkerCodec) Unmarshal(b []byte, v any) error {
	if frame, ok := v.(*[]byte); ok {
		*frame = slices.Clone(b)
		return nil
	}
	return proto.Unmarshal(b, v.(proto.Message))
}

func sharedWorkerConn(socket string) (*grpc.ClientConn, error) {
	return grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(sharedWorkerCodec{})))
}

func sharedBytesField(b []byte, field protowire.Number) (result [][]byte, err error) {
	for len(b) != 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		if num == field && typ == protowire.BytesType {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			result = append(result, v)
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
	}
	return result, nil
}

func sharedAppendField(b []byte, field protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, field, protowire.BytesType), value)
}

func sharedStrings(b []byte, field protowire.Number) ([]string, error) {
	values, err := sharedBytesField(b, field)
	if err != nil {
		return nil, err
	}
	result := make([]string, len(values))
	for i, val := range values {
		result[i] = string(val)
	}
	return result, nil
}

func (l *sharedWorkerLease) start() error {
	if err := os.Mkdir(l.dir, 0711); err != nil {
		return err
	}
	runnerDir := filepath.Join(l.dir, "run")
	if err := os.Mkdir(runnerDir, 0700); err != nil {
		return err
	}
	if err := os.Chown(runnerDir, l.uid, l.gid); err != nil {
		return err
	}
	config, err := json.Marshal(map[string]any{
		"global": struct{}{}, "buildDirectoryPath": l.buildDir(), "setTmpdirEnvironmentVariable": true,
		"grpcServers": []any{map[string]any{"listenPaths": []string{l.backend}, "authenticationPolicy": map[string]any{"allow": struct{}{}}}},
	})
	if err != nil {
		return err
	}
	cfg := filepath.Join(l.dir, "runner.json")
	if err := os.WriteFile(cfg, config, 0644); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(l.dir, "runner.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(filepath.Join(sharedContainerWorkerDir, "bb_runner"), cfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(l.uid), Gid: uint32(l.gid), Groups: []uint32{uint32(l.gid)}}}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Dir = filepath.Join(l.leaseDir, "home")
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + cmd.Dir, "TMPDIR=" + filepath.Join(l.leaseDir, "tmp")}
	if err := cmd.Start(); err != nil {
		return err
	}
	l.runner = cmd
	l.runnerDone = make(chan struct{})
	go func() {
		if err := cmd.Wait(); err != nil && l.ctx.Err() == nil {
			log.Printf("shared Mac runner %s: %v", l.id, err)
		}
		close(l.runnerDone)
	}()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		if fi, err := os.Lstat(l.backend); err == nil && fi.Mode()&os.ModeSocket != 0 {
			break
		}
		select {
		case <-l.ctx.Done():
			return l.ctx.Err()
		case <-l.runnerDone:
			return errors.New("shared Mac runner stopped before startup")
		case <-deadline.C:
			return errors.New("shared Mac runner socket did not appear")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// The runner must bind as the lease user. After binding, only the
	// gate may connect to its socket.
	if err := os.Chown(runnerDir, 0, 0); err != nil {
		return err
	}
	l.mu.Lock()
	l.ready = true
	l.mu.Unlock()
	return nil
}

func (g *sharedWorkerGate) dispatch(slot int, _ any, s grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(s)
	var b, reply []byte
	if err := s.RecvMsg(&b); err != nil {
		return err
	}
	if method == sharedRunnerRPC+"CheckReadiness" {
		return s.SendMsg(&reply)
	}
	if method != sharedRunnerRPC+"Run" {
		return status.Error(codes.Unimplemented, "unsupported shared Mac runner method")
	}
	g.mu.Lock()
	l := g.slots[slot]
	g.mu.Unlock()
	if l == nil {
		return status.Error(codes.FailedPrecondition, "inactive shared Mac runner slot")
	}
	data, base, err := l.bind(b)
	if err != nil {
		return err
	}
	l.mu.Lock()
	if !l.ready || l.closing || l.actionDir != "" {
		l.mu.Unlock()
		return status.Error(codes.FailedPrecondition, "shared Mac runner lease is unavailable")
	}
	l.actionDir = base
	err = l.prepareAction(base)
	l.mu.Unlock()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(s.Context())
	defer cancel()
	stop := context.AfterFunc(l.ctx, cancel)
	defer stop()
	conn, err := sharedWorkerConn(l.backend)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.Invoke(ctx, method, &data, &reply); err != nil {
		return err
	}
	return s.SendMsg(&reply)
}

// RunSharedMacWorkerGate serves the private Buildbarn control and runner sockets in a Mac VM.
func RunSharedMacWorkerGate(ctx context.Context, root, state string) error {
	backend, err := sharedWorkerConn(filepath.Join(root, "admin", "control"))
	if err != nil {
		return err
	}
	defer backend.Close()
	g := &sharedWorkerGate{root: root, state: state, scheduler: backend, revoked: make(map[string]struct{})}
	uids := make(map[int]struct{}, len(g.accounts))
	for i := range g.accounts {
		account, err := lookupSharedWorkerAccount(ctx, strconv.Itoa(i))
		if err != nil {
			return err
		}
		if _, duplicate := uids[account.uid]; duplicate {
			return errors.New("duplicate shared Mac runner account UID")
		}
		uids[account.uid] = struct{}{}
		g.accounts[i] = account
	}
	for i := range g.slots {
		lis, err := net.Listen("unix", filepath.Join(g.slotDir(strconv.Itoa(i)), "ctl", "gate"))
		if err != nil {
			return err
		}
		s := grpc.NewServer(grpc.ForceServerCodec(sharedWorkerCodec{}), grpc.UnknownServiceHandler(func(v any, ss grpc.ServerStream) error { return g.dispatch(i, v, ss) }))
		defer s.Stop()
		go func() {
			if err := s.Serve(lis); err != nil {
				log.Printf("shared Mac runner slot %d: %v", i, err)
			}
		}()
	}
	lis, err := net.Listen("unix", filepath.Join(root, "admin", "gate"))
	if err != nil {
		return err
	}
	defer lis.Close()
	stop := context.AfterFunc(ctx, func() { _ = lis.Close() })
	defer stop()
	for {
		c, err := lis.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			var req sharedWorkerControl
			if err := json.NewDecoder(io.LimitReader(c, 4096)).Decode(&req); err != nil {
				return
			}
			slot, err := g.control(ctx, req)
			r := sharedWorkerControlResult{Slot: slot}
			if err != nil {
				r.Error = err.Error()
			}
			_ = json.NewEncoder(c).Encode(r)
		}()
	}
}

// InvokeSharedMacWorkerGate sends one control request to the worker in a Mac VM.
func InvokeSharedMacWorkerGate(ctx context.Context, root, raw string, out io.Writer) error {
	var request sharedWorkerControl
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		return err
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(root, "admin", "gate"))
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := json.NewEncoder(c).Encode(request); err != nil {
		return err
	}
	var r sharedWorkerControlResult
	if err := json.NewDecoder(c).Decode(&r); err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	if r.Slot != "" {
		_, err = fmt.Fprintln(out, sharedWorkerSlotResult+r.Slot)
	}
	return err
}
