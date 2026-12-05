package mac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adrg/xdg"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/internal/userconfig"
)

// AllocationStatus describes provider records and ownership, with no VM power
// state guarantee. ActiveOperations counts live operation locks for shared
// VMs and active reservation files for SSH. Nil counts and deadlines mean
// that this data is unavailable.
type AllocationStatus struct {
	Provider         string     `json:"provider"`
	Name             string     `json:"name"`
	Mode             string     `json:"mode"`
	State            string     `json:"state"`
	ActiveOperations *int       `json:"activeOperations,omitempty"`
	IdleUntil        *time.Time `json:"idleUntil,omitempty"`
	TraceIDs         []string   `json:"traceIDs,omitempty"`
}

// AllocationInventory covers local provider records and the configured SSH
// endpoints. Warnings describe sources that could not be read.
type AllocationInventory struct {
	Allocations []AllocationStatus `json:"allocations"`
	Warnings    []string           `json:"warnings"`
}

// CurrentAllocations reads existing records without initializing a provider,
// changing any records, or starting VM tools.
func CurrentAllocations(ctx context.Context) (AllocationInventory, error) {
	if host := os.Getenv("DAGGER_MAC_HOST"); host != "" {
		return remoteHostInventory(ctx, host)
	}
	return localAllocations(ctx)
}

func remoteHostInventory(ctx context.Context, host string) (AllocationInventory, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd, err := sshVMHostCommand(ctx, host, "dagger", "internal-mac-status")
	if err != nil {
		return AllocationInventory{}, err
	}
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return AllocationInventory{}, fmt.Errorf("inspect Mac VM host %s: %w", host, err)
	}
	var inventory AllocationInventory
	if err := json.Unmarshal(out, &inventory); err != nil {
		return AllocationInventory{}, fmt.Errorf("read Mac VM host inventory: %w", err)
	}
	return inventory, nil
}

// WriteVMHostInventory serves the SSH status command without recursively
// consulting host selection from the remote login environment.
func WriteVMHostInventory(ctx context.Context, w io.Writer) error {
	inventory, err := localAllocations(ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(inventory)
}

func localAllocations(ctx context.Context) (AllocationInventory, error) {
	p := newProvider(ctx, "", userconfig.Path(), os.Getenv("DAGGER_CONFIG") != "", xdg.DataHome)
	defer p.cancel()
	cache, err := os.UserCacheDir()
	result := AllocationInventory{
		Allocations: []AllocationStatus{},
		Warnings:    []string{},
	}
	if err != nil {
		result.warn("Mac cache", err)
	} else {
		result.local(filepath.Join(cache, "dagger"))
	}
	if p.configErr != nil {
		result.warn("Mac configuration", p.configErr)
	} else {
		machines := slices.Clone(p.config)
		if p.useDefault {
			switch {
			case p.defaultErr == nil:
				machines = append(machines, p.defaultMac)
			case !errors.Is(p.defaultErr, errNoPreparedDefaultMac):
				result.warn("Default Mac registration", p.defaultErr)
			}
		}
		result.sshPools(ctx, machines)
	}
	return result, ctx.Err()
}

func ownerTraceID(ctx context.Context) string {
	id := trace.SpanContextFromContext(ctx).TraceID()
	if id.IsValid() {
		return id.String()
	}
	return ""
}

func recordOwnerTrace(ctx context.Context, path string) {
	id := ownerTraceID(ctx)
	if id == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return
	}
	_, _ = io.WriteString(f, id+"\n")
	_ = f.Close()
}

func (row *AllocationStatus) addTraceID(value string) {
	id, err := trace.TraceIDFromHex(value)
	if err == nil && !slices.Contains(row.TraceIDs, id.String()) {
		row.TraceIDs = append(row.TraceIDs, id.String())
	}
}

func (row *AllocationStatus) readTraceID(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 34))
	if err == nil {
		row.addTraceID(strings.TrimRight(string(data), "\n"))
	}
}

func (i *AllocationInventory) warn(source string, err error) {
	i.Warnings = append(i.Warnings, fmt.Sprintf("%s: %v", source, err))
}

func (i *AllocationInventory) entries(dir string) []os.DirEntry {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && (!info.IsDir() || info.Mode().Perm()&0077 != 0) {
		err = errors.New("expected a private provider directory")
	}
	if err == nil {
		var entries []os.DirEntry
		entries, err = os.ReadDir(dir)
		if err == nil {
			return entries
		}
	}
	i.warn(dir, err)
	return nil
}

func (i *AllocationInventory) local(root string) {
	cua := filepath.Join(root, cuaStateDirectory)
	i.dedicated(cua, "cua")
	i.shared(filepath.Join(cua, "shared"), "cua")
	// Each Lume executable (including remote wrappers) has its own registry.
	for _, kind := range []string{"mac-allocations-v1", lumeSharedStore} {
		store := filepath.Join(root, kind)
		entries, err := os.ReadDir(store)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			i.warn(store, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() || !sharedKeyPattern.MatchString(entry.Name()) {
				continue
			}
			dir := filepath.Join(store, entry.Name())
			if kind == lumeSharedStore {
				i.shared(dir, "lume")
			} else {
				i.dedicated(dir, "lume")
			}
		}
	}
}

// observeLock opens an existing lock without creating or changing its file.
// A successful shared lock shows no exclusive owner at the instant of the check.
func observeLock(path string) (*flock.Flock, bool, error) {
	lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
	free, err := lock.TryRLock()
	if err != nil || !free {
		return nil, free, errors.Join(err, lock.Close())
	}
	return lock, true, nil
}

func (i *AllocationInventory) dedicated(dir, provider string) {
	for _, entry := range i.entries(dir) {
		name, record := strings.CutSuffix(entry.Name(), ".lease")
		prefix := lumeAllocationPrefix
		if provider == "cua" {
			prefix = cuaGuestPrefix
		}
		id, valid := strings.CutPrefix(name, prefix)
		if !record || !valid || !affinityID.MatchString(strings.ToUpper(id)) || !entry.Type().IsRegular() {
			continue
		}
		row := AllocationStatus{Provider: provider, Name: name, Mode: "exclusive", State: "unknown"}
		lockPath := filepath.Join(dir, entry.Name())
		if provider == "lume" {
			lockPath = lumeAllocationJournal(dir).lock(name).Path()
		}
		lock, free, err := observeLock(lockPath)
		if lock != nil {
			_ = lock.Close()
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The journal may have disappeared since the directory listing.
			if _, statErr := os.Lstat(filepath.Join(dir, entry.Name())); errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			i.warn(name, err)
		case err != nil:
			i.warn(name, err)
		case free:
			row.State = "stale"
		case provider == "cua":
			row.State = "locked"
			row.readTraceID(lockPath)
			// A Lume lock can belong to another VM in the same bucket.
		}
		i.Allocations = append(i.Allocations, row)
	}
}

func (i *AllocationInventory) shared(dir, provider string) {
	for _, entry := range i.entries(dir) {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !sharedKeyPattern.MatchString(key) || !entry.Type().IsRegular() {
			continue
		}
		pool := sharedMacPool{dir: dir, key: key}
		if provider == "cua" {
			// The registry reader uses this field only to allow lowercase names.
			pool.cua = &cuaMachines{}
		}
		lock, free, lockErr := observeLock(pool.lock().Path())
		row, err := sharedAllocation(pool, provider, free, time.Now())
		if lock != nil {
			_ = lock.Close()
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			i.warn(entry.Name(), err)
			if row.Name == "" {
				continue
			}
		}
		if lockErr != nil {
			i.warn(entry.Name(), lockErr)
		}
		i.Allocations = append(i.Allocations, row)
	}
}

func sharedAllocation(pool sharedMacPool, provider string, consistent bool, now time.Time) (AllocationStatus, error) {
	vm, err := pool.read()
	if err != nil {
		return AllocationStatus{}, err
	}
	row := AllocationStatus{Provider: provider, Name: vm.Name, Mode: "shared", State: "unknown"}
	if !consistent {
		return row, nil
	}
	entries, err := os.ReadDir(filepath.Join(pool.dir, vm.Name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return row, err
	}
	active, stale := 0, false
	for _, entry := range entries {
		id, op := strings.CutPrefix(entry.Name(), "op-")
		if !op {
			continue
		}
		if !entry.Type().IsRegular() || !affinityID.MatchString(id) {
			return row, fmt.Errorf("invalid Mac operation reference %q", entry.Name())
		}
		lock, free, err := observeLock(filepath.Join(pool.dir, vm.Name, entry.Name()))
		if err != nil {
			return row, err
		}
		if free {
			stale = true
			_ = lock.Close()
		} else {
			active++
			row.readTraceID(filepath.Join(pool.dir, vm.Name, entry.Name()))
		}
	}
	row.ActiveOperations = &active
	switch {
	case vm.Draining:
		row.State = "draining"
	case stale:
		row.State = "stale"
	case active != 0:
		row.State = "active"
	case vm.IdleUntil.After(now):
		row.State = "idle-grace"
		row.IdleUntil = &vm.IdleUntil
	case !vm.Ready && vm.Endpoint == "":
		row.State = "unready"
	default:
		row.State = "retained"
	}
	return row, nil
}

const inspectSSHReservation = `
set -eu
pool=$1
if [ ! -e "$pool" ] && [ ! -L "$pool" ]; then
    test -r "${pool%/*}" && test -x "${pool%/*}"
    printf 'unreserved unknown 0\n'
    exit
fi
test -d "$pool" && test ! -L "$pool" && test -O "$pool" && test -r "$pool" && test -x "$pool"
if [ ! -e "$pool/lock" ] && [ ! -L "$pool/lock" ]; then
    test ! -e "$pool/lease"
    printf 'unreserved unknown 0\n'
    exit
fi
test -f "$pool/lock" && test ! -L "$pool/lock"
exec /usr/bin/lockf -kn -t 0 "$pool/lock" /bin/sh -c '
    set -eu
    lease=$1/lease
    if [ ! -e "$lease" ]; then
        printf "unreserved unknown 0\n"
        exit
    fi
    test -d "$lease" && test -r "$lease" && test -x "$lease"
    if [ ! -f "$lease/ready" ]; then
        printf "quarantined unknown -\n"
        exit
    fi
    test -d "$lease/active" && test -r "$lease/active" && test -x "$lease/active"
    sharing=$(cat "$lease/sharing")
    mode=exclusive
    if [ -n "$sharing" ]; then mode=shared; fi
    state=active
    if [ -e "$lease/draining" ]; then state=draining; fi
    active=0
    for file in "$lease"/active/*; do
        if [ -f "$file" ]; then active=$((active + 1)); fi
    done
    test "$active" -gt 0
    printf "%s %s %s\n" "$state" "$mode" "$active"
    for file in "$lease"/active/*; do
        if [ -f "$file" ] && [ ! -L "$file" ]; then
            owner=$(head -c 33 "$file") || continue
            case "$owner" in
                ""|*[!0-9a-f]*) continue ;;
            esac
            if [ "${#owner}" -eq 32 ]; then printf "%s\n" "$owner"; fi
        fi
    done
' inspect-reservation "$pool"
`

func (i *AllocationInventory) sshPools(parent context.Context, machines []machine) {
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	type endpointConfig struct {
		m        machine
		endpoint string
	}
	// Several flavors can use the same SSH account and reservation directory.
	// Probe it once if they also use the same host key and client identity.
	type sshTarget struct {
		endpoint, identityFile, knownHostsFile, hostKeyAlias, registrationPin string
	}
	seen := make(map[sshTarget]struct{})
	var endpoints []endpointConfig
	for _, m := range machines {
		if m.OS != "macos" || m.Provider != "ssh" {
			continue
		}
		for _, endpoint := range m.Endpoints {
			target := sshTarget{endpoint, m.IdentityFile, m.KnownHostsFile, m.HostKeyAlias, m.RegistrationPin}
			if _, ok := seen[target]; ok {
				continue
			}
			seen[target] = struct{}{}
			endpoints = append(endpoints, endpointConfig{m, endpoint})
		}
	}

	rows := make([]AllocationStatus, len(endpoints))
	failures := make([]error, len(endpoints))
	var workers sync.WaitGroup
	limit := make(chan struct{}, 8)
	for n, e := range endpoints {
		workers.Go(func() {
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				rows[n] = sshAllocation(e.endpoint)
				failures[n] = ctx.Err()
				return
			}
			rows[n], failures[n] = inspectSSHAllocation(ctx, e.m, e.endpoint)
		})
	}
	workers.Wait()
	for n, row := range rows {
		i.Allocations = append(i.Allocations, row)
		if failures[n] != nil {
			i.warn(row.Name, failures[n])
		}
	}
}

func sshAllocation(endpoint string) AllocationStatus {
	name := endpoint
	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil {
			name = "invalid SSH endpoint"
		} else {
			// Keep the account in the name because a host can have multiple
			// configured accounts. Never include passwords, queries or paths.
			name = u.Host
			if u.User != nil {
				name = u.User.Username() + "@" + name
			}
		}
	}
	return AllocationStatus{Provider: "ssh", Name: name, Mode: "unknown", State: "unknown"}
}

func inspectSSHAllocation(parent context.Context, m machine, endpoint string) (AllocationStatus, error) {
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	row := sshAllocation(endpoint)
	g := &guest{config: m, endpoint: endpoint}
	opts, err := g.sshOptions()
	if err != nil {
		return row, err
	}
	command := argv([]string{"/bin/sh", "-c", inspectSSHReservation, "inspect-reservation", reservation})
	opts = append([]string{"-o", "UpdateHostKeys=no"}, opts...)
	cmd := exec.CommandContext(ctx, g.sshProgram(), append(opts, "--", endpoint, "export LC_ALL=C LANG=C; "+command)...)
	// Avoid displaying raw SSH diagnostics, which may include configuration
	// details or untrusted text from the remote login.
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return row, ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == sshPoolBusy {
			row.State = "updating"
			return row, nil
		}
		return row, fmt.Errorf("could not read SSH reservation: %w", err)
	}
	err = parseSSHAllocation(&row, string(output))
	return row, err
}

func parseSSHAllocation(row *AllocationStatus, output string) error {
	fields := strings.Fields(output)
	if len(fields) >= 3 {
		switch fields[0] {
		case "unreserved":
			if len(fields) == 3 && fields[1] == "unknown" && fields[2] == "0" {
				count := 0
				row.State, row.ActiveOperations = fields[0], &count
				return nil
			}
		case "quarantined":
			if len(fields) == 3 && fields[1] == "unknown" && fields[2] == "-" {
				row.State = fields[0]
				return nil
			}
		case "active", "draining":
			count, err := strconv.Atoi(fields[2])
			if err == nil && count > 0 && (fields[1] == "exclusive" || fields[1] == "shared") {
				row.State, row.Mode, row.ActiveOperations = fields[0], fields[1], &count
				for _, owner := range fields[3:] {
					row.addTraceID(owner)
				}
				return nil
			}
		}
	}
	return errors.New("invalid SSH Mac reservation status")
}
