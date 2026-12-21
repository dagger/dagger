package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/dagger/dagger/engine/session/windowsvm/workspace"
)

// Never use a path from the wire on the VM host.
func (p *provider) Run(s windowsvm.Provider_RunServer) error {
	first, err := s.Recv()
	if err != nil {
		return err
	}
	if len(first.Data) != 0 || first.Plan == nil {
		return errors.New("expected a Windows plan")
	}
	plan := first.Plan
	if _, err := p.placement(plan); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "windows-transfer-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := receiveWindowsInput(s, plan, dir); err != nil {
		return err
	}
	result, err := p.execute(s.Context(), plan, dir, s)
	if err != nil {
		return err
	}
	if err := s.Send(&windowsvm.Output{Result: result}); err != nil {
		return err
	}
	if !plan.ExportWorkspace {
		return nil
	}
	file, err := os.Open(filepath.Join(dir, "output.tar"))
	if err != nil {
		return err
	}
	defer file.Close()
	buf := make([]byte, 128<<10)
	for {
		n, err := file.Read(buf)
		if n > 0 {
			if sendErr := s.Send(&windowsvm.Output{Data: buf[:n]}); sendErr != nil {
				return sendErr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func receiveWindowsInput(s windowsvm.Provider_RunServer, plan *windowsvm.Plan, dir string) error {
	var total int64
	var dst *os.File
	current := -1
	defer func() {
		if dst != nil {
			dst.Close()
		}
	}()
	for {
		f, err := s.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if f.Uploaded {
			break
		}
		i := int(f.Step)
		if f.Plan != nil || i < current || i >= len(plan.Commands) || !plan.Commands[i].Overlay || len(f.Data) == 0 {
			return errors.New("invalid Windows input step")
		}
		total += int64(len(f.Data))
		if total > workspace.MaxBytes {
			return errors.New("inputs for Windows exceed 512 MiB")
		}
		if current != i {
			if dst != nil {
				if err := dst.Close(); err != nil {
					return err
				}
			}
			current = i
			dst, err = os.Create(filepath.Join(dir, strconv.Itoa(i)+".tar"))
			if err != nil {
				return err
			}
		}
		if _, err := dst.Write(f.Data); err != nil {
			return err
		}
	}
	if dst != nil {
		if err := dst.Close(); err != nil {
			return err
		}
		dst = nil
	}
	return nil
}
