package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type packedMacSystemCopy struct {
	digest  string
	archive *os.File
}

type macCopyReplayKey struct {
	Digest string
	Home   bool
}

// macCopyReplayKeys accepts only deterministic filesystem overlays.
func macCopyReplayKeys(replay []*mac.Command) ([]macCopyReplayKey, error) {
	var keys []macCopyReplayKey
	for _, cmd := range replay {
		digest := cmd.GetFileDigest()
		raw, err := hex.DecodeString(digest)
		if err != nil || len(raw) != sha256.Size || hex.EncodeToString(raw) != digest ||
			len(cmd.GetArgs()) != 0 || cmd.GetRoot() || cmd.GetCacheKey() != "" {
			return nil, errors.New("cached Mac action requires filesystem-only replay")
		}
		keys = append(keys, macCopyReplayKey{Digest: digest, Home: cmd.FileHome})
	}
	return keys, nil
}

func (m *Mac) packSystemCommands(ctx context.Context, state *resolvedMacState) ([]*mac.Command, error) {
	if len(m.SystemCopies) == 0 {
		return m.System, nil
	}
	commands := make([]*mac.Command, 0, len(m.System)+len(m.SystemCopies))
	previous := 0
	for _, group := range m.SystemCopies {
		if group.AfterCommands < previous || group.AfterCommands > len(m.System) || group.Overlay.Self() == nil {
			return nil, errors.New("invalid Mac filesystem copy recipe")
		}
		commands = append(commands, m.System[previous:group.AfterCommands]...)
		previous = group.AfterCommands

		copy, err := packMacSystemCopy(ctx, group.Overlay)
		if err != nil {
			return nil, fmt.Errorf("pack Mac filesystem copy: %w", err)
		}
		state.copies = append(state.copies, copy)
		commands = append(commands, &mac.Command{FileDigest: copy.digest, FileHome: group.Home})
	}
	return append(commands, m.System[previous:]...), nil
}

func packMacSystemCopy(ctx context.Context, overlay dagql.ObjectResult[*Directory]) (_ packedMacSystemCopy, rerr error) {
	ctx, step := dagql.BeginStep(ctx, "pack Mac filesystem copy")
	defer func() { step.End(rerr) }()

	archive, err := os.CreateTemp("", "dagger-mac-copy-*.tar")
	if err != nil {
		return packedMacSystemCopy{}, err
	}
	packed := packedMacSystemCopy{archive: archive}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, packed.close())
		}
	}()
	hash := sha256.New()
	if err := overlay.Self().Mount(ctx, overlay, func(root string) error {
		return macexec.WriteInputArchive(ctx, root, io.MultiWriter(archive, hash))
	}); err != nil {
		return packedMacSystemCopy{}, err
	}
	packed.digest = hex.EncodeToString(hash.Sum(nil))
	return packed, nil
}

func (copy packedMacSystemCopy) close() error {
	return errors.Join(copy.archive.Close(), os.Remove(copy.archive.Name()))
}

func (s *resolvedMacState) closeCopies() error {
	var err error
	for _, copy := range s.copies {
		err = errors.Join(err, copy.close())
	}
	s.copies = nil
	return err
}

func (s *resolvedMacState) stageCopies(ctx context.Context) error {
	for _, copy := range s.copies {
		if _, err := copy.archive.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := uploadMacSystemCopy(ctx, s.client, s.lease.Environment, copy.digest, copy.archive); err != nil {
			if status.Code(err) == codes.Unimplemented {
				return fmt.Errorf("update the Dagger client to a version that supports Mac file copies: %w", err)
			}
			return fmt.Errorf("stage Mac filesystem copy: %w", err)
		}
	}
	return s.closeCopies()
}

func uploadMacSystemCopy(ctx context.Context, client mac.MachinesClient, environment, digest string, archive io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.StageFile(ctx)
	if err != nil {
		return err
	}
	err = stream.Send(&mac.StageFileRequest{Environment: environment, Digest: digest})
	buffer := make([]byte, 32*1024)
	for err == nil {
		n, readErr := archive.Read(buffer)
		if n > 0 {
			err = stream.Send(&mac.StageFileRequest{Data: buffer[:n]})
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return errors.Join(readErr, err)
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	_, err = stream.CloseAndRecv()
	return err
}
