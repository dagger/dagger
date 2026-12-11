package macexec

import (
	"bufio"
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/dagger/dagger/engine/session/mac"
	"go.opentelemetry.io/otel/trace"
)

type macLiveCPU struct {
	runCtx           context.Context
	run              trace.Span
	shift            time.Duration
	start, last      time.Time
	userUS, systemUS int64
}

func (cpu *macLiveCPU) follow(parent context.Context, live macLiveOutput) func() {
	if live.client == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	dispatched := time.Now()
	go func() {
		defer close(done)
		defer cancel()
		// The worker records samples in a file, including ones taken before
		// Connect. Short actions can use the final Buildbarn report alone.
		delay := time.NewTimer(4 * time.Second)
		defer delay.Stop()
		select {
		case <-ctx.Done():
			return
		case <-delay.C:
			if ctx.Err() != nil {
				return
			}
		}
		stream, err := live.connect(ctx, "cpu")
		if err != nil {
			return
		}
		scanner := bufio.NewScanner(&macStreamReader{stream: stream})
		scanner.Buffer(make([]byte, 256), 1024)
		if !scanner.Scan() || !cpu.syncClock(scanner.Bytes(), time.Now()) {
			return
		}
		for scanner.Scan() {
			cpu.sample(parent, dispatched, scanner.Bytes())
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

type macStreamReader struct {
	stream  mac.Machines_ConnectClient
	pending []byte
}

func (r *macStreamReader) Read(dst []byte) (int, error) {
	for len(r.pending) == 0 {
		chunk, err := r.stream.Recv()
		if err != nil {
			return 0, err
		}
		r.pending = chunk.GetData()
	}
	n := copy(dst, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (cpu *macLiveCPU) syncClock(data []byte, received time.Time) bool {
	var clock struct {
		UnixNano int64 `json:"clock_unix_nano"`
	}
	if err := json.Unmarshal(data, &clock); err != nil || clock.UnixNano <= 0 {
		return false
	}
	// The handshake is stamped on the worker immediately before it
	// replays the file. A single offset preserves the elapsed times.
	cpu.shift = received.Sub(time.Unix(0, clock.UnixNano))
	return true
}

func (cpu *macLiveCPU) sample(ctx context.Context, dispatched time.Time, data []byte) {
	var sample struct {
		TimeUnixNano int64           `json:"time_unix_nano"`
		UserUS       *int64          `json:"user_us"`
		SystemUS     *int64          `json:"system_us"`
		RSSBytes     json.RawMessage `json:"rss_bytes"`
	}
	if err := json.Unmarshal(data, &sample); err != nil || sample.TimeUnixNano <= 0 ||
		sample.UserUS == nil || sample.SystemUS == nil {
		return
	}
	user, system := *sample.UserUS, *sample.SystemUS
	if user < cpu.userUS || system < cpu.systemUS || user > math.MaxInt64-system {
		return
	}
	workerTime := time.Unix(0, sample.TimeUnixNano)
	at := workerTime.Add(cpu.shift)
	phase := "periodic"
	if cpu.run == nil {
		if user != 0 || system != 0 {
			return
		}
		if at.Before(dispatched) {
			// Keep any clock correction within the engine's request.
			cpu.shift = dispatched.Sub(workerTime)
			at = workerTime.Add(cpu.shift)
		}
		phase = "startup"
	} else {
		elapsed := at.Sub(cpu.last)
		delta := user + system - cpu.userUS - cpu.systemUS
		// Real readings are seconds apart and cannot accrue more CPU
		// time than the Mac can spend across its logical processors.
		const maxLogicalCPUs = 256
		if elapsed < 250*time.Millisecond || delta > maxLogicalCPUs*elapsed.Microseconds() {
			return
		}
	}
	// A later packet can reach the engine more quickly than the clock
	// handshake did. Wait for small differences before publishing.
	if ahead := time.Until(at); ahead > 0 {
		if ahead > 250*time.Millisecond {
			return
		}
		timer := time.NewTimer(ahead)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
	if cpu.run == nil {
		cpu.start = at
		cpu.runCtx, cpu.run = startRemoteCommand(ctx, at)
	}
	cpu.last, cpu.userUS, cpu.systemUS = at, user, system
	usage := processUsage{
		userUS: user, systemUS: system, hasUser: true, hasSystem: true,
	}
	if len(sample.RSSBytes) > 0 {
		var rss *int64
		if err := json.Unmarshal(sample.RSSBytes, &rss); err == nil && rss != nil && *rss >= 0 {
			usage.rssBytes = rss
		}
	}
	recordResources(cpu.runCtx, cpu.run, usage, at, time.Time{}, phase)
}
