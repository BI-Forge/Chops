package stream_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"clickhouse-ops/internal/api/stream"
	"clickhouse-ops/internal/clickhouse/repository"
)

const testPollInterval = 10 * time.Millisecond

// fakeStatsSource records every call the publisher makes.
type fakeStatsSource struct {
	mu          sync.Mutex
	runningCall int
	logFilters  []repository.QueryLogFilter
}

func (f *fakeStatsSource) GetRunningCount(_ context.Context, _ repository.QueryLogFilter) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runningCall++
	return 1, nil
}

func (f *fakeStatsSource) GetLogCounts(_ context.Context, filter repository.QueryLogFilter) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logFilters = append(f.logFilters, filter)
	return 10, 2, nil
}

func (f *fakeStatsSource) counts() (running, logs int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runningCall, len(f.logFilters)
}

func (f *fakeStatsSource) filters() []repository.QueryLogFilter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]repository.QueryLogFilter(nil), f.logFilters...)
}

func newTestPublisher(t *testing.T) (*stream.QueryLogStatsPublisher, *fakeStatsSource) {
	t.Helper()
	src := &fakeStatsSource{}
	p := stream.NewQueryLogStatsPublisher(src, newTestBroadcaster(), nil, testPollInterval)
	t.Cleanup(p.Stop)
	return p, src
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(testPollInterval / 2)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func presetFilter(preset string, width time.Duration) repository.QueryLogFilter {
	to := time.Now().UTC().Truncate(time.Second)
	return repository.QueryLogFilter{Node: "n1", From: to.Add(-width), To: to, RangePreset: preset}
}

func TestStatsPublisherStopsPollingAfterRelease(t *testing.T) {
	p, src := newTestPublisher(t)

	release := p.Acquire("u1", presetFilter("1h", time.Hour))
	waitFor(t, "first poll", func() bool { r, _ := src.counts(); return r >= 2 })

	release()
	if got := p.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after release = %d, want 0", got)
	}

	// Let any in-flight tick finish, then make sure nothing else hits ClickHouse.
	time.Sleep(3 * testPollInterval)
	before, _ := src.counts()
	time.Sleep(5 * testPollInterval)
	after, _ := src.counts()
	if after != before {
		t.Fatalf("poller kept querying after release: %d -> %d calls", before, after)
	}

	release() // idempotent
	if got := p.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after double release = %d, want 0", got)
	}
}

func TestStatsPublisherSharedPollerLivesUntilLastRelease(t *testing.T) {
	p, src := newTestPublisher(t)

	releaseA := p.Acquire("u1", presetFilter("1h", time.Hour))
	releaseB := p.Acquire("u1", presetFilter("1h", time.Hour))
	if got := p.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount = %d, want 1 shared poller", got)
	}

	releaseA()
	if got := p.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount after first release = %d, want 1", got)
	}
	before, _ := src.counts()
	waitFor(t, "polling to continue", func() bool { r, _ := src.counts(); return r > before })

	releaseB()
	if got := p.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after last release = %d, want 0", got)
	}
}

func TestStatsPublisherSeparatePollersPerUser(t *testing.T) {
	p, _ := newTestPublisher(t)

	releaseA := p.Acquire("u1", presetFilter("1h", time.Hour))
	defer releaseA()
	releaseB := p.Acquire("u2", presetFilter("1h", time.Hour))
	defer releaseB()

	if got := p.ActiveCount(); got != 2 {
		t.Fatalf("ActiveCount = %d, want 2", got)
	}
}

func TestStatsPublisherRelativeRangeSlidesWithTime(t *testing.T) {
	p, src := newTestPublisher(t)

	// Two connections opened at different moments for "last 1h" share one poller.
	first := presetFilter("1h", time.Hour)
	second := first
	second.From = second.From.Add(-time.Minute)
	second.To = second.To.Add(-time.Minute)
	defer p.Acquire("u1", first)()
	defer p.Acquire("u1", second)()
	if got := p.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount = %d, want 1 (relative ranges must not be keyed by absolute time)", got)
	}

	// The window must move forward with the clock while keeping its width.
	waitFor(t, "window to slide", func() bool {
		fs := src.filters()
		return len(fs) >= 2 && fs[len(fs)-1].To.After(fs[0].To)
	})
	for _, f := range src.filters() {
		if w := f.To.Sub(f.From); w != time.Hour {
			t.Fatalf("window width = %v, want 1h", w)
		}
	}
}

func TestStatsPublisherClosedRangeQueriesLogOnce(t *testing.T) {
	p, src := newTestPublisher(t)

	to := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	defer p.Acquire("u1", repository.QueryLogFilter{Node: "n1", From: to.Add(-7 * 24 * time.Hour), To: to})()

	waitFor(t, "several ticks", func() bool { r, _ := src.counts(); return r >= 5 })
	if _, logs := src.counts(); logs != 1 {
		t.Fatalf("GetLogCounts called %d times for a closed range, want 1", logs)
	}
}

func TestStatsPublisherOpenRangeKeepsQueryingLog(t *testing.T) {
	p, src := newTestPublisher(t)

	from := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	to := time.Now().UTC().Add(time.Hour).Truncate(time.Second) // still in progress
	defer p.Acquire("u1", repository.QueryLogFilter{Node: "n1", From: from, To: to})()

	waitFor(t, "repeated log queries", func() bool { _, logs := src.counts(); return logs >= 3 })
}

func TestStatsPublisherPublishesToSubscriber(t *testing.T) {
	b := newTestBroadcaster()
	src := &fakeStatsSource{}
	p := stream.NewQueryLogStatsPublisher(src, b, nil, testPollInterval)
	defer p.Stop()

	filter := presetFilter("1h", time.Hour)
	topic := stream.QueryLogStatsTopic("u1", stream.NewFilterKey(filter))
	updates, unsub := b.Subscribe(context.Background(), topic, "u1")
	defer unsub()

	defer p.Acquire("u1", filter)()

	evt := awaitEvent(t, updates)
	stats, ok := stream.DecodeQueryLogStatsPayload(evt)
	if !ok || evt.Err != nil {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if stats.Running != 1 || stats.Finished != 10 || stats.Error != 2 {
		t.Fatalf("stats = %+v, want running=1 finished=10 error=2", *stats)
	}
}
