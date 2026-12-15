package mac

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var errNoPreparedDefaultMac = errors.New("no prepared default Mac is registered")

var localSSHUser = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

func readDefaultMac(dataHome string) (machine, error) {
	dir, err := defaultMacDirectory(dataHome)
	if err != nil {
		return machine{}, err
	}
	var m machine
	m.OS, m.Provider, m.Flavor = "macos", "ssh", "default"
	m.AllowTerminal = true
	m.Reset = []string{"/bin/sh", "-c", `exec "$HOME/bin/dagger-mac-reset"`}
	data, err := readBootstrapFile(dir, "endpoint")
	if err != nil {
		return machine{}, err
	}
	endpoint, err := localMacEndpoint(strings.TrimSpace(data))
	if err != nil {
		return machine{}, err
	}
	m.Endpoints = []string{endpoint.String()}
	m.IdentityFile = filepath.Join(dir, "id_ed25519")
	m.KnownHostsFile = filepath.Join(dir, "known_hosts")
	m.RegistrationPin, err = pinDefaultMacKeys(m, endpoint.Host)
	if err != nil {
		return machine{}, err
	}
	platform, err := readBootstrapFile(dir, "platform")
	if err == nil {
		if err := readDefaultMacPlatform(&m, platform); err != nil {
			return machine{}, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return machine{}, err
	}
	revision, err := readBootstrapFile(dir, "revision")
	if err == nil {
		revision = strings.TrimSuffix(revision, "\n")
		if !platformValue(revision) {
			return machine{}, errors.New("invalid revision in the default Mac registration")
		}
		if m.Arch != "" {
			m.Revision = revision
			m.TrustDomain = "registered-local"
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return machine{}, err
	}
	return m, nil
}

func defaultMacDirectory(dataHome string) (string, error) {
	// Resolve the user's data home, then require actual directories below it.
	// Check the whole path so another user cannot replace a verified directory.
	root, err := filepath.EvalSymlinks(dataHome)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errNoPreparedDefaultMac
	}
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(root) {
		return "", errors.New("use an absolute data directory for the default Mac registration")
	}
	if strings.Contains(root, "${") || strings.ContainsAny(root, "\r\n\t") {
		return "", errors.New("the default Mac data directory contains unsupported SSH path characters")
	}
	dir := filepath.Join(root, "dagger", "mac", "default")
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) && path == dir {
			return "", errNoPreparedDefaultMac
		}
		if err != nil {
			return "", err
		}
		uid, known := defaultMacOwner(info)
		owner := uid == os.Geteuid()
		p, mode := info.Mode().Perm(), info.Mode()
		if !known || !info.IsDir() || (path == dir && (!owner || p&0077 != 0)) ||
			(!owner && uid != 0) || (p&0022 != 0 && (uid != 0 || mode&os.ModeSticky == 0)) {
			return "", fmt.Errorf("use a private, user-owned default Mac registration directory, found unsafe path %q", path)
		}
		if path == filepath.Dir(path) {
			return dir, nil
		}
	}
}

type invalidBootstrapFileError string

func (err invalidBootstrapFileError) Error() string { return string(err) }

func readBootstrapFile(dir, name string) (string, error) {
	const maxSize = 64 << 10
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("check default Mac registration file %q: %w", name, err)
	}
	if !safeBootstrapFile(info, name) {
		return "", invalidBootstrapFileError(fmt.Sprintf("use a regular user-owned file for default Mac registration file %q", name))
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open default Mac registration file %q: %w", name, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("check open default Mac registration file %q: %w", name, err)
	}
	if !os.SameFile(opened, info) || !safeBootstrapFile(opened, name) {
		return "", invalidBootstrapFileError(fmt.Sprintf("default Mac registration file %q changed while opening it", name))
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return "", fmt.Errorf("cannot read default Mac registration file %q: %w", name, err)
	}
	if len(raw) > maxSize {
		return "", invalidBootstrapFileError(fmt.Sprintf("cannot read default Mac registration file %q", name))
	}
	return string(raw), nil
}

func safeBootstrapFile(info fs.FileInfo, name string) bool {
	uid, ok := defaultMacOwner(info)
	mode := info.Mode()
	private := name == "id_ed25519" || name == "desktop-password" || name == "password"
	return ok && uid == os.Geteuid() && mode.IsRegular() && mode.Perm()&0022 == 0 &&
		(!private || mode.Perm()&0077 == 0)
}

func localMacEndpoint(raw string) (*url.URL, error) {
	endpoint, err := url.Parse(raw)
	if err == nil && endpoint.Scheme == "ssh" && endpoint.User != nil {
		_, password := endpoint.User.Password()
		port, portErr := strconv.ParseUint(endpoint.Port(), 10, 16)
		if !password && localSSHUser.MatchString(endpoint.User.Username()) &&
			// Limit registration to the literal addresses used by the local setup.
			(endpoint.Hostname() == "127.0.0.1" || endpoint.Hostname() == "::1") &&
			portErr == nil && port != 0 &&
			endpoint.Path == "" && endpoint.RawQuery == "" && !endpoint.ForceQuery && endpoint.Fragment == "" &&
			raw == "ssh://"+endpoint.User.Username()+"@"+net.JoinHostPort(endpoint.Hostname(), strconv.FormatUint(port, 10)) {
			return endpoint, nil
		}
	}
	return nil, errors.New("the default Mac endpoint must be ssh://USER@127.0.0.1:PORT or ssh://USER@[::1]:PORT")
}

func (m machine) verifyRegistrationPin() error {
	endpoint, err := localMacEndpoint(m.Endpoints[0])
	if err != nil {
		return err
	}
	host := endpoint.Host
	if m.HostKeyAlias != "" {
		host = m.HostKeyAlias
	}
	pin, err := pinDefaultMacKeys(m, host)
	if err != nil {
		return err
	}
	if m.RegistrationPin != pin {
		return errors.New("the default Mac registration keys changed during this session")
	}
	return nil
}

func bootstrapSSHPath(path string) string {
	return strconv.Quote(strings.ReplaceAll(path, "%", "%%"))
}

func pinDefaultMacKeys(m machine, address string) (string, error) {
	dir := filepath.Dir(m.KnownHostsFile)
	private, err := readBootstrapFile(dir, "id_ed25519")
	if err != nil {
		return "", err
	}
	key, err := ssh.ParsePrivateKey([]byte(private))
	if err != nil || key.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return "", errors.New("use an unencrypted Ed25519 identity for the default Mac registration")
	}
	hosts, err := readBootstrapFile(dir, "known_hosts")
	if err != nil {
		return "", err
	}
	pinned := knownhosts.Normalize(address)
	remaining := []byte(hosts)
	found := false
	for len(remaining) != 0 {
		marker, names, _, _, rest, err := ssh.ParseKnownHosts(remaining)
		if errors.Is(err, io.EOF) && found {
			break // Blank or comment-only lines can follow the key.
		}
		if err != nil || marker != "" || len(names) != 1 || names[0] != pinned {
			return "", fmt.Errorf("pin the host key for %q in the default Mac known_hosts", pinned)
		}
		found, remaining = true, rest
	}
	if !found {
		return "", fmt.Errorf("pin the host key for %q in the default Mac known_hosts", pinned)
	}
	data := []byte(ssh.FingerprintSHA256(key.PublicKey()) + "\n" + hosts)
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (m machine) probeDefaultMac(ctx context.Context) (machine, error) {
	const probe = `
set -eu
test "$(uname -s)" = Darwin
uname -m
sw_vers -productVersion
sw_vers -buildVersion
version=
build=
if xcode=$(xcodebuild -version 2>/dev/null); then
  version=$(printf '%s\n' "$xcode" | sed -n '1s/^Xcode //p')
  build=$(printf '%s\n' "$xcode" | sed -n '2s/^Build version //p')
fi
printf '%s\n' "$version" "$build" end
`
	g := newGuest(m)
	g.endpoint = m.Endpoints[0]
	data, err := g.run(ctx, probe, nil)
	if err != nil {
		return m, fmt.Errorf("describe the prepared default Mac: %w", err)
	}
	data, ok := strings.CutSuffix(data, "\nend")
	if !ok {
		return m, errors.New("the prepared default Mac returned an incomplete platform description")
	}
	if err := readDefaultMacPlatform(&m, data+"\n"); err != nil {
		return m, err
	}
	return m, nil
}

func readDefaultMacPlatform(m *machine, data string) error {
	rows := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
	if len(rows) != 5 || (rows[0] != "arm64" && rows[0] != "x86_64") ||
		!platformValue(rows[1]) || !platformValue(rows[2]) || (rows[3] == "") != (rows[4] == "") ||
		(rows[3] != "" && (!platformValue(rows[3]) || !platformValue(rows[4]))) {
		return errors.New("invalid platform in the default Mac registration")
	}
	m.Arch, m.MacOSVersion, m.MacOSBuild, m.XcodeVersion, m.XcodeBuild = rows[0], rows[1], rows[2], rows[3], rows[4]
	return nil
}

func platformValue(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for _, r := range value {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}
