package engineutil

import (
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
)

func TestAllowSeccompSyscalls(t *testing.T) {
	mempolicy := []string{"get_mempolicy", "set_mempolicy", "mbind"}
	defaultRule := specs.LinuxSyscall{Names: []string{"read"}, Action: specs.ActAllow}

	t.Run("adds a rule", func(t *testing.T) {
		spec := &specs.Spec{Linux: &specs.Linux{Seccomp: &specs.LinuxSeccomp{
			Syscalls: []specs.LinuxSyscall{defaultRule},
		}}}
		allowSeccompSyscalls(spec, mempolicy)
		require.Equal(t, []specs.LinuxSyscall{
			defaultRule,
			{Names: mempolicy, Action: specs.ActAllow},
		}, spec.Linux.Seccomp.Syscalls)
	})

	t.Run("no syscalls leaves the profile", func(t *testing.T) {
		spec := &specs.Spec{Linux: &specs.Linux{Seccomp: &specs.LinuxSeccomp{
			Syscalls: []specs.LinuxSyscall{defaultRule},
		}}}
		allowSeccompSyscalls(spec, nil)
		require.Equal(t, []specs.LinuxSyscall{defaultRule}, spec.Linux.Seccomp.Syscalls)
	})

	t.Run("no profile stays without one", func(t *testing.T) {
		spec := &specs.Spec{Linux: &specs.Linux{}}
		allowSeccompSyscalls(spec, mempolicy)
		require.Nil(t, spec.Linux.Seccomp)
	})
}
