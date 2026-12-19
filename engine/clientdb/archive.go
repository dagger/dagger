package clientdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// HighWater is a fixed inclusive cursor; zero denotes an empty stream.
type HighWater struct{ Spans, Logs, Metrics int64 }
type SelectSpansRangeParams struct{ AfterID, ThroughID, Limit int64 }
type SelectLogsRangeParams struct{ AfterID, ThroughID, Limit int64 }
type SelectMetricsRangeParams struct{ AfterID, ThroughID, Limit int64 }

// Checkpoint is a persistence barrier, not merely an in-memory high water.
// Producers must be quiesced to use the returned cut for finalization.
func (s *DB) Checkpoint(ctx context.Context) (HighWater, error) {
	cut := HighWater{s.spans.highWater(), s.logs.highWater(), s.metrics.highWater()}
	for _, sync := range []func(context.Context) error{s.spans.checkpoint, s.logs.checkpoint, s.metrics.checkpoint} {
		if err := sync(ctx); err != nil {
			return HighWater{}, err
		}
	}
	// Sync directory entries as well as stream contents before a manifest refers to them.
	dir, err := os.Open(filepath.Dir(s.logs.spill.file.Name()))
	if err != nil {
		return HighWater{}, err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	return cut, err
}

// FlushLogs writes the in-memory log tail to its file without fsyncing, so
// restore-critical rows survive the engine process being killed. Session end
// still Checkpoints for real durability.
func (s *DB) FlushLogs(ctx context.Context) error { return s.logs.flush(ctx) }

// FlushSpans is FlushLogs for the span tail: a spanned call's frame rides its
// call span alone, so an unsealed restore needs those rows on file too.
func (s *DB) FlushSpans(ctx context.Context) error { return s.spans.flush(ctx) }

// AppendLogsDurably appends rows like AppendLogs, but readers see them only
// once they, and every span and log row appended before them, are on file, as
// FlushSpans and FlushLogs put them: a client never sees rows a killed engine
// could lose. Appends meanwhile don't wait for the write, but readers see them
// only after these rows. The returned stats' FlushDuration is how long the
// call waited for the write, which is less than the write takes if ctx ends
// first.
//
// The write carries on if ctx ends first, and the rows are shown when it
// succeeds. If writing the log rows fails, the log stream has failed for good
// and takes no more rows, so they stay hidden. If only writing the span rows
// fails, the rows are shown anyway: holding them would hide every later log
// row of a working stream.
func (s *DB) AppendLogsDurably(ctx context.Context, rows []Log) (AppendStats, error) {
	stats, release, err := s.logs.appendHeld(rows)
	if err != nil {
		return stats, fmt.Errorf("append logs: %w", err)
	}
	flushStart := time.Now()
	done := make(chan error, 1)
	go func() {
		ctx := context.WithoutCancel(ctx)
		spansErr := s.FlushSpans(ctx)
		logsErr := s.FlushLogs(ctx)
		if logsErr == nil {
			release()
		}
		done <- errors.Join(spansErr, logsErr)
	}()
	select {
	case err := <-done:
		stats.FlushDuration = time.Since(flushStart)
		return stats, err
	case <-ctx.Done():
		stats.FlushDuration = time.Since(flushStart)
		return stats, context.Cause(ctx)
	}
}

// HighWater reports the current end of each stream without a persistence
// barrier. Use it only for a store no producer writes to anymore, such as an
// archive whose session ended without sealing.
func (s *DB) HighWater() HighWater {
	return HighWater{s.spans.highWater(), s.logs.highWater(), s.metrics.highWater()}
}
func (s *DB) SelectSpansRange(ctx context.Context, p SelectSpansRangeParams) ([]Span, error) {
	return s.spans.Range(ctx, p.AfterID, p.ThroughID, storeLimit(p.Limit))
}
func (s *DB) SelectLogsRange(ctx context.Context, p SelectLogsRangeParams) ([]Log, error) {
	return s.logs.Range(ctx, p.AfterID, p.ThroughID, storeLimit(p.Limit))
}
func (s *DB) SelectMetricsRange(ctx context.Context, p SelectMetricsRangeParams) ([]Metric, error) {
	return s.metrics.Range(ctx, p.AfterID, p.ThroughID, storeLimit(p.Limit))
}
func (s *DB) SizeBytes() (int64, error) {
	var total int64
	for _, file := range []*os.File{s.spans.spill.file, s.logs.spill.file, s.metrics.spill.file} {
		stat, err := file.Stat()
		if err != nil {
			return 0, err
		}
		total += stat.Size()
	}
	return total, nil
}
