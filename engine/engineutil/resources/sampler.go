package resources

import (
	"context"
	"fmt"
	"path/filepath"

	enginetel "github.com/dagger/dagger/engine/telemetry"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"
)

const (
	defaultMountpoint = "/sys/fs/cgroup"
)

type Sampler struct {
	cgroupPath  string
	commonAttrs attribute.Set

	ioStat     *ioStatSampler
	ioPressure *ioPressureSampler

	cpuStat     *cpuStatSampler
	cpuPressure *cpuPressureSampler

	memoryCurrent *memoryCurrentSampler
	memoryPeak    *memoryPeakSampler

	netNS             *netNSSampler
	cgroupUnavailable bool
}

func NewSampler(
	cgroupNSSubpath string,
	netNS BKNetworkSampler,
	meter metric.Meter,
	commonAttrs attribute.Set,
) (*Sampler, error) {
	s := &Sampler{
		cgroupPath:  filepath.Join(defaultMountpoint, cgroupNSSubpath),
		commonAttrs: commonAttrs,
	}
	var err error

	s.ioStat, err = newIOStatSampler(s.cgroupPath, meter, s.commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create ioStat sampler: %w", err)
	}

	s.ioPressure, err = newIOPressureSampler(s.cgroupPath, meter, s.commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create ioPressure sampler: %w", err)
	}

	s.cpuStat, err = newCPUStatSampler(s.cgroupPath, meter, s.commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create cpuStat sampler: %w", err)
	}

	s.cpuPressure, err = newCPUPressureSampler(s.cgroupPath, meter, s.commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create cpuPressure sampler: %w", err)
	}

	s.memoryCurrent, err = newMemoryCurrentSampler(s.cgroupPath, meter, s.commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create memoryCurrentSampler sampler: %w", err)
	}

	s.memoryPeak, err = newMemoryPeakSampler(s.cgroupPath, meter, s.commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create memoryCurrentSampler sampler: %w", err)
	}

	s.netNS, err = newNetNSSampler(netNS, meter, commonAttrs)
	if err != nil {
		return nil, fmt.Errorf("failed to create netNS sampler: %w", err)
	}

	return s, nil
}

func (s *Sampler) Sample(ctx context.Context) error {
	var eg errgroup.Group

	eg.Go(func() error {
		return s.SampleUsage(ctx)
	})

	eg.Go(func() error {
		return s.SampleOther(ctx)
	})

	return eg.Wait()
}

// Mount counters start at zero for this exec; unlike a pooled veth, they must
// not be baselined after mount setup has already transferred data.
func (s *Sampler) SetMountNetwork(mounts BKNetworkSampler) {
	s.netNS.mounts = mounts
}

// Do not present container-only usage as an inclusive exec total if a mount
// helper could not join the execution's cgroup.
func (s *Sampler) DisableCgroupSamples() { s.cgroupUnavailable = true }

// SetExitMemoryEvents gives the sampler the memory.events that the executor
// read when the container ended. The samples after it record those counts
// rather than reading the file again.
func (s *Sampler) SetExitMemoryEvents(events MemoryEvents) {
	s.memoryCurrent.exitEvents.Store(&events)
}

// SampleUsage reads total CPU and current memory, the readings workload
// export copies.
func (s *Sampler) SampleUsage(ctx context.Context) error {
	if s.cgroupUnavailable {
		enginetel.RecordResourceAvailability(ctx, "cpu.stat", false)
		enginetel.RecordResourceAvailability(ctx, "memory.current", false)
		// A kill is a positive count, which the container's processes alone
		// can make true: only totals would be wrong without the mount helpers.
		return s.memoryCurrent.sampleWorkloadMemoryEvents(ctx)
	}
	var eg errgroup.Group

	eg.Go(func() error {
		return s.cpuStat.sample(ctx)
	})

	eg.Go(func() error {
		return s.memoryCurrent.sample(ctx)
	})

	return eg.Wait()
}

// SampleOther reads every sampler not read by SampleUsage.
func (s *Sampler) SampleOther(ctx context.Context) error {
	if s.cgroupUnavailable {
		return s.netNS.sample(ctx)
	}
	var eg errgroup.Group

	eg.Go(func() error {
		return s.ioStat.sample(ctx)
	})

	eg.Go(func() error {
		return s.ioPressure.sample(ctx)
	})

	eg.Go(func() error {
		return s.cpuPressure.sample(ctx)
	})

	eg.Go(func() error {
		return s.memoryPeak.sample(ctx)
	})

	eg.Go(func() error {
		return s.netNS.sample(ctx)
	})

	return eg.Wait()
}

type int64GaugeSample struct {
	gauge metric.Int64Gauge
	attrs attribute.Set
	value *int64
}

func (s *int64GaugeSample) add(value int64) {
	if s.value == nil {
		s.value = new(int64)
	}
	*s.value += value
}

func (s *int64GaugeSample) record(ctx context.Context) {
	if s.value == nil {
		return
	}
	s.gauge.Record(ctx, *s.value, metric.WithAttributeSet(s.attrs))
}

func newInt64GaugeSample(gauge metric.Int64Gauge, attrs attribute.Set) int64GaugeSample {
	return int64GaugeSample{
		gauge: gauge,
		attrs: attrs,
	}
}
