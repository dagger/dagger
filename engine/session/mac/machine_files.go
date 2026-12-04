package mac

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type stagedMacFile struct {
	environment string
	digest      string
}

func (p *Provider) StageFile(stream Machines_StageFileServer) (rerr error) {
	ctx, span := p.startRPC(stream.Context(), "Stage Mac files")
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer done()

	req, err := receive(ctx, stream.Recv)
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "the Mac file archive requires a header")
	}
	if err != nil {
		return err
	}
	key := stagedMacFile{environment: req.Environment, digest: req.Digest}
	if !validMacFileDigest(key.digest) {
		return status.Error(codes.InvalidArgument, "the Mac file archive requires a lowercase hexadecimal SHA-256 digest")
	}
	if _, _, err := p.lookup(key.environment, ""); err != nil {
		return err
	}

	file, err := os.CreateTemp("", "dagger-mac-files-")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	hash := sha256.New()
	dst := io.MultiWriter(file, hash)
	for {
		if _, err := dst.Write(req.Data); err != nil {
			return err
		}
		req, err = receive(ctx, stream.Recv)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if req.Environment != "" || req.Digest != "" {
			return status.Error(codes.InvalidArgument, "send the Mac file archive header once")
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != key.digest {
		return status.Error(codes.InvalidArgument, "the Mac file archive does not match its digest")
	}
	if err := file.Close(); err != nil {
		return err
	}

	p.mu.Lock()
	if p.stagedFiles[key] == "" {
		if p.stagedFiles == nil {
			p.stagedFiles = make(map[stagedMacFile]string)
		}
		p.stagedFiles[key] = file.Name()
		keep = true
	}
	p.mu.Unlock()
	return send(ctx, func() error { return stream.SendAndClose(&StageFileResponse{}) })
}

func validMacFileDigest(digest string) bool {
	if len(digest) != sha256.Size*2 || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (p *Provider) stagedMacFile(environment, digest string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stagedFiles[stagedMacFile{environment: environment, digest: digest}]
}

func (p *Provider) checkOperation(m machine, environment string, cmd *Command) error {
	if cmd.GetFileDigest() == "" && !cmd.GetFileHome() {
		return m.checkSystem(cmd)
	}
	if !validMacFileDigest(cmd.FileDigest) || len(cmd.Args) != 0 || cmd.Root || cmd.CacheKey != "" {
		return status.Error(codes.InvalidArgument, "invalid Mac file operation")
	}
	if p.stagedMacFile(environment, cmd.FileDigest) == "" {
		return status.Error(codes.FailedPrecondition, "stage the Mac file archive before using it")
	}
	return nil
}

func (p *Provider) runOperation(ctx context.Context, g *guest, environment string, cmd *Command) error {
	if cmd.FileDigest == "" {
		return g.system(ctx, cmd)
	}
	archive, err := os.Open(p.stagedMacFile(environment, cmd.FileDigest))
	if err != nil {
		return err
	}
	defer archive.Close()
	return g.applyMachineFiles(ctx, cmd.FileHome, archive)
}
