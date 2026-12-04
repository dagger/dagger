//go:build !linux && !darwin

package macexec

import (
	"io/fs"
	"time"
)

type fileIdentity struct{}

func hardlinkIdentity(fs.FileInfo) (fileIdentity, bool) { return fileIdentity{}, false }

func attributeUnsupported(err error) bool { return err != nil }

func setSymlinkTime(string, time.Time) error { return nil }
