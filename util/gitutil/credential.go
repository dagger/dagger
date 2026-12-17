package gitutil

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Git calls the helper with the URL that received the challenge, including
// the repository path. No credentials are inherited by submodule processes.
type CredentialLookup func(context.Context, string) (string, string, error)

type credentialReply struct{ Username, Password string }

// WithCredentialProvider serves Git credential requests until cleanup.
func WithCredentialProvider(ctx context.Context, lookup CredentialLookup) (Option, func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp("", "dagger-git-")
	if err != nil {
		return nil, nil, err
	}
	path := filepath.Join(dir, "credential.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		os.Remove(dir)
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if err := conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
					return
				}
				var remote string
				if json.NewDecoder(io.LimitReader(conn, 65536)).Decode(&remote) != nil {
					return
				}
				user, password, err := lookup(ctx, remote)
				if err != nil {
					return
				}
				if user == "" {
					user = "x-access-token"
				}
				if err := conn.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
					return
				}
				_ = json.NewEncoder(conn).Encode(credentialReply{user, password})
			}()
		}
	}()
	cleanup := func() error {
		cancel()
		return errors.Join(ln.Close(), os.Remove(dir))
	}
	const helper = `!"$DAGGER_GIT_HELPER" git-credential`
	return func(cli *GitCLI) {
		WithConfig(map[string]string{
			"credential.useHttpPath": "true",
			"credential.helper":      helper,
			"http.followRedirects":   "initial",
		})(cli)
		WithEnv("DAGGER_GIT_HELPER="+exe, "DAGGER_GIT_CREDENTIAL_SOCKET="+path, "GIT_ASKPASS=false")(cli)
	}, cleanup, nil
}

// GitCredential implements the get operation of Git's credential protocol.
// Ignore store and erase. Providers control their own credential lifetimes.
func GitCredential(op string, in io.Reader, out io.Writer) error {
	if op != "get" {
		return nil
	}
	u := url.URL{}
	fields := bufio.NewScanner(in)
	for fields.Scan() {
		line := fields.Text()
		if line == "" {
			break
		}
		name, value, _ := strings.Cut(line, "=")
		switch name {
		case "protocol":
			u.Scheme = value
		case "host":
			u.Host = value
		case "path":
			u.Path = "/" + value
		}
	}
	if err := fields.Err(); err != nil {
		return err
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path == "" || strings.ContainsAny(u.Host, "/@?#\\\r\n") {
		return errors.New("invalid Git HTTP credential request")
	}
	conn, err := net.Dial("unix", os.Getenv("DAGGER_GIT_CREDENTIAL_SOCKET"))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(u.String()); err != nil {
		return err
	}
	var cred credentialReply
	if err := json.NewDecoder(conn).Decode(&cred); err != nil {
		return err
	}
	if cred.Password == "" || strings.ContainsAny(cred.Username+cred.Password, "\r\n\x00") {
		return errors.New("invalid credential")
	}
	_, err = fmt.Fprintf(out, "username=%s\npassword=%s\n\n", cred.Username, cred.Password)
	return err
}
