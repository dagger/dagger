package engineutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	runc "github.com/containerd/go-runc"
	"github.com/dagger/dagger/engine/engineutil/resources"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/wcprof"
	resourcestypes "github.com/dagger/dagger/internal/buildkit/executor/resources/types"
)

func TestExecUsageCgroup(t *testing.T) {
	for _, tc := range []struct {
		path, scope, want string
	}{
		{"/dagger/exec-1", wcprof.UsageScopeMountHelpers, cgroupMountpoint + "/dagger/exec-1/sshfs"},
		{"/dagger/exec-1", wcprof.UsageScopeExecCgroup, cgroupMountpoint + "/dagger/exec-1"},
		{"system.slice:dagger:exec-1", wcprof.UsageScopeMountHelpers, ""}, // a systemd scope: no path
		{"", wcprof.UsageScopeExecCgroup, ""},
	} {
		if got := execUsageCgroup(tc.path, tc.scope); got != tc.want {
			t.Errorf("execUsageCgroup(%q, %q) = %q, want %q", tc.path, tc.scope, got, tc.want)
		}
	}
}

// usageFixture lays out an exec's resource cgroup and its mount helpers'
// sshfs child under a temporary root, with the given helpers' peak (none if
// "").
func usageFixture(t *testing.T, helpersPeak string) string {
	t.Helper()
	root := t.TempDir()
	prev := execUsageRoot
	execUsageRoot = root
	t.Cleanup(func() { execUsageRoot = prev })
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("dagger/x/cpu.stat", "usage_usec 1600\nuser_usec 1250\nsystem_usec 350\n")
	write("dagger/x/memory.peak", "8192\n")
	write("dagger/x/memory.stat", "anon 4096\npgfault 900\npgmajfault 20\nthp_fault_alloc 3\n")
	write("dagger/x/cpu.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=7000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1000\n")
	write("dagger/x/memory.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=500\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=100\n")
	write("dagger/x/sshfs/cpu.stat", "usage_usec 100\nuser_usec 50\nsystem_usec 50\n")
	if helpersPeak != "" {
		write("dagger/x/sshfs/memory.peak", helpersPeak)
	}
	return "/dagger/x"
}

// usageMountResources is an exec's mount helpers as recordExecUsage sees them:
// whether one ran (active), and whether all joined the exec's cgroup.
type usageMountResources struct{ active, available bool }

func (usageMountResources) Prepare(*exec.Cmd) (func() error, error) {
	return func() error { return nil }, nil
}
func (r usageMountResources) Active() bool    { return r.active }
func (r usageMountResources) Available() bool { return r.available }
func (usageMountResources) Sample() (*resourcestypes.NetworkSample, error) {
	return &resourcestypes.NetworkSample{}, nil
}
func (usageMountResources) Close() error { return nil }

func TestRecordExecUsage(t *testing.T) {
	path := usageFixture(t, "4096\n")
	read := func(mr enginetel.ExecMountResources, profiled bool) map[string]wcprof.Usage {
		t.Helper()
		state := &execState{id: "x", resourceCgroupPath: path, profUsageWanted: profiled, mountResources: mr}
		recordExecUsage(t.Context(), state, wcprof.UsageScopeExecCgroup)
		recordExecUsage(t.Context(), state, wcprof.UsageScopeMountHelpers)
		return state.profUsage
	}
	wantExec := wcprof.Usage{CPUUserUS: 1250, CPUSystemUS: 350, MemPeakBytes: 8192,
		MinorFaults: 880, MajorFaults: 20, HugeFaults: 3, CPUStallUS: 7000, MemStallUS: 500}
	wantHelpers := wcprof.Usage{CPUUserUS: 50, CPUSystemUS: 50, MemPeakBytes: 4096}

	// Not profiled: nothing is read, though the cgroups are readable.
	if got := read(usageMountResources{active: true, available: true}, false); got != nil {
		t.Errorf("unprofiled exec read usage: %v", got)
	}
	// No mount helper ran: the exec cgroup alone, the workload's own usage.
	for _, mr := range []enginetel.ExecMountResources{nil, usageMountResources{available: true}} {
		got := read(mr, true)
		if len(got) != 1 || got[wcprof.UsageScopeExecCgroup] != wantExec {
			t.Errorf("without a helper (%v): %+v", mr, got)
		}
	}
	// A helper ran: both, so the workload's usage is the difference.
	got := read(usageMountResources{active: true, available: true}, true)
	if len(got) != 2 || got[wcprof.UsageScopeExecCgroup] != wantExec || got[wcprof.UsageScopeMountHelpers] != wantHelpers {
		t.Errorf("with a helper: %+v", got)
	}
	// A helper outside the exec's cgroup: neither reading would hold it.
	if got := read(usageMountResources{active: true, available: false}, true); got != nil {
		t.Errorf("with a helper outside the exec's cgroup: %+v", got)
	}
}

func TestRecordExecUsageWithoutPeak(t *testing.T) {
	path := usageFixture(t, "")
	state := &execState{id: "x", resourceCgroupPath: path, profUsageWanted: true, mountResources: usageMountResources{active: true, available: true}}
	recordExecUsage(t.Context(), state, wcprof.UsageScopeMountHelpers)
	if got := state.profUsage[wcprof.UsageScopeMountHelpers]; got != (wcprof.Usage{CPUUserUS: 50, CPUSystemUS: 50}) {
		t.Errorf("mount helpers' usage without memory.peak %+v", got)
	}
}

func TestSetExecUsageAttrsOmitsUnknownPeak(t *testing.T) {
	sr, _, span := newRecordingRoot("exec.run")
	state := &execState{profUsage: map[string]wcprof.Usage{
		wcprof.UsageScopeMountHelpers: {CPUUserUS: 50, CPUSystemUS: 50},
		wcprof.UsageScopeExecCgroup: {CPUUserUS: 1250, CPUSystemUS: 350, MemPeakBytes: 8192,
			MinorFaults: 880, MajorFaults: 20, HugeFaults: 3, CPUStallUS: 7000, MemStallUS: 500},
	}}
	setExecUsageAttrs(span, state)
	span.End()
	got := map[string]int64{}
	for _, kv := range sr.Ended()[0].Attributes() {
		got[string(kv.Key)] = kv.Value.AsInt64()
	}
	want := map[string]int64{
		"wcprof.usage.mount_helpers.cpu_user_us":   50,
		"wcprof.usage.mount_helpers.cpu_system_us": 50,
		"wcprof.usage.exec_cgroup.cpu_user_us":     1250,
		"wcprof.usage.exec_cgroup.cpu_system_us":   350,
		"wcprof.usage.exec_cgroup.mem_peak_bytes":  8192,
		"wcprof.usage.exec_cgroup.faults_minor":    880,
		"wcprof.usage.exec_cgroup.faults_major":    20,
		"wcprof.usage.exec_cgroup.faults_huge":     3,
		"wcprof.usage.exec_cgroup.cpu_stall_us":    7000,
		"wcprof.usage.exec_cgroup.mem_stall_us":    500,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %d, want %d", k, got[k], v)
		}
	}
	for _, unknown := range []string{"mem_peak_bytes", "faults_minor", "cpu_stall_us"} {
		if _, ok := got["wcprof.usage.mount_helpers."+unknown]; ok {
			t.Errorf("an unknown mount helpers' %s was reported", unknown)
		}
	}
}

// memoryEventsFixture lays out an exec's resource cgroup with the given
// memory.events under a temporary root.
func memoryEventsFixture(t *testing.T, events string) string {
	t.Helper()
	root := t.TempDir()
	prev := execUsageRoot
	execUsageRoot = root
	t.Cleanup(func() { execUsageRoot = prev })
	dir := filepath.Join(root, "dagger", "x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if events != "" {
		if err := os.WriteFile(filepath.Join(dir, "memory.events"), []byte(events), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return "/dagger/x"
}

func TestReadExecMemoryEvents(t *testing.T) {
	path := memoryEventsFixture(t, "low 0\nhigh 0\nmax 0\noom 0\noom_kill 2\noom_group_kill 0\n")
	got := readExecMemoryEvents(t.Context(), &execState{id: "x", resourceCgroupPath: path})
	if got == nil || *got != (resources.MemoryEvents{OOMKill: 2}) {
		t.Errorf("events: %+v", got)
	}
	// No reading, no counts: an unreadable file, and a path that isn't one.
	path = memoryEventsFixture(t, "")
	if got := readExecMemoryEvents(t.Context(), &execState{id: "x", resourceCgroupPath: path}); got != nil {
		t.Errorf("a cgroup without memory.events: %+v", got)
	}
	if got := readExecMemoryEvents(t.Context(), &execState{id: "x", resourceCgroupPath: "system.slice:dagger:exec-1"}); got != nil {
		t.Errorf("a systemd scope: %+v", got)
	}
}

func TestSetExecMemoryEventsAttrs(t *testing.T) {
	read := func(events *resources.MemoryEvents) map[string]int64 {
		t.Helper()
		sr, _, span := newRecordingRoot("exec.run")
		setExecMemoryEventsAttrs(span, &execState{memoryEvents: events})
		span.End()
		got := map[string]int64{}
		for _, kv := range sr.Ended()[0].Attributes() {
			got[string(kv.Key)] = kv.Value.AsInt64()
		}
		return got
	}
	// A kill from outside the exec, and a limit inside it.
	for _, tc := range []struct {
		events       resources.MemoryEvents
		oomKill, oom int64
	}{
		{resources.MemoryEvents{OOMKill: 1}, 1, 0},
		{resources.MemoryEvents{OOMKill: 2, OOM: 2}, 2, 2},
		{resources.MemoryEvents{}, 0, 0},
	} {
		got := read(&tc.events)
		if len(got) != 2 || got["dagger.io/execution.memory.oom_kill"] != tc.oomKill || got["dagger.io/execution.memory.oom"] != tc.oom {
			t.Errorf("events %+v: attributes %v", tc.events, got)
		}
	}
	// Without a reading, the span has neither: absent isn't zero.
	if got := read(nil); len(got) != 0 {
		t.Errorf("without a reading: %v", got)
	}
}

// An exec that the kernel's OOM killer killed fails with an error that says
// so. An exec that exited 0 doesn't, even when a process of it was killed.
func TestExitErrorOOM(t *testing.T) {
	killed := &resources.MemoryEvents{OOMKill: 1}
	err := exitError(t.Context(), "", killed, &runc.ExitError{Status: 137}, nil)
	if err == nil || !strings.Contains(err.Error(), "exit code: 137: out of memory") {
		t.Errorf("killed exec: %v", err)
	}
	for name, events := range map[string]*resources.MemoryEvents{"no kill": {}, "no reading": nil} {
		err := exitError(t.Context(), "", events, &runc.ExitError{Status: 137}, nil)
		if err == nil || strings.Contains(err.Error(), "out of memory") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := exitError(t.Context(), "", killed, nil, nil); err != nil {
		t.Errorf("exit 0 with a kill: %v", err)
	}
}
