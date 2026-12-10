package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"clickhouse-ops/internal/api/v1/models"
	"clickhouse-ops/internal/clickhouse/repository"
	"clickhouse-ops/internal/logger"
)

const (
	defaultStatsPollInterval = 2 * time.Second
	defaultStatsQueryTimeout = 5 * time.Second

	// queryLogSettleDelay is how long after a range ends its query_log counts can still change
	// (query_log is flushed asynchronously). Ranges that ended earlier than this are treated as
	// closed: their finished/error counts are fetched once and reused.
	queryLogSettleDelay = time.Minute
)

// QueryLogStatsSource is the data source used by QueryLogStatsPublisher.
type QueryLogStatsSource interface {
	GetRunningCount(ctx context.Context, filter repository.QueryLogFilter) (int64, error)
	GetLogCounts(ctx context.Context, filter repository.QueryLogFilter) (finished int64, failed int64, err error)
}

// QueryLogStatsPublisher publishes query log stats to the broadcaster.
// One background poller runs per user+filter combination, and only while at least one
// subscriber holds it (see Acquire).
type QueryLogStatsPublisher struct {
	source      QueryLogStatsSource
	broadcaster *Broadcaster
	logger      *logger.Logger

	pollInterval time.Duration
	queryTimeout time.Duration

	mu     sync.Mutex
	active map[string]*statsPoller // key: "userID:filterKey"
}

type statsPoller struct {
	cancel context.CancelFunc
	refs   int
}

// FilterKey represents a unique combination of filters.
// For relative ranges (RangePreset set) From/To are empty: the window slides with time,
// so every viewer of e.g. "last 1h" shares one poller.
type FilterKey struct {
	Node        string
	User        string
	Search      string
	Last        string
	From        string
	To          string
	RangePreset string
}

// Key returns a string representation of the filter key
func (f FilterKey) Key() string {
	data, _ := json.Marshal(f)
	return string(data)
}

// NewFilterKey builds the poller/topic key for a filter.
func NewFilterKey(filter repository.QueryLogFilter) FilterKey {
	key := FilterKey{
		Node:        filter.Node,
		User:        filter.User,
		Search:      filter.Search,
		Last:        filter.RangePreset,
		RangePreset: filter.RangePreset,
	}
	if filter.RangePreset == "" {
		key.From = filter.From.Format(time.RFC3339)
		key.To = filter.To.Format(time.RFC3339)
	}
	return key
}

// NewQueryLogStatsPublisher creates a query log stats publisher tied to a broadcaster
func NewQueryLogStatsPublisher(source QueryLogStatsSource, broadcaster *Broadcaster, log *logger.Logger, pollInterval time.Duration) *QueryLogStatsPublisher {
	if pollInterval <= 0 {
		pollInterval = defaultStatsPollInterval
	}

	return &QueryLogStatsPublisher{
		source:       source,
		broadcaster:  broadcaster,
		logger:       log,
		pollInterval: pollInterval,
		queryTimeout: defaultStatsQueryTimeout,
		active:       make(map[string]*statsPoller),
	}
}

// Acquire makes sure a poller runs for the user+filter combination and registers the caller
// as one of its holders. The returned release func must be called when the caller (an SSE
// connection) goes away; the poller stops when its last holder releases it.
// release is idempotent.
func (p *QueryLogStatsPublisher) Acquire(userID string, filter repository.QueryLogFilter) (release func()) {
	if userID == "" {
		return func() {}
	}

	filterKey := NewFilterKey(filter)
	key := fmt.Sprintf("%s:%s", userID, filterKey.Key())

	p.mu.Lock()
	poller, exists := p.active[key]
	if !exists {
		ctx, cancel := context.WithCancel(context.Background())
		poller = &statsPoller{cancel: cancel}
		p.active[key] = poller
		go p.runPublisher(ctx, userID, filterKey, filter)
	}
	poller.refs++
	p.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() { p.release(key, poller) })
	}
}

func (p *QueryLogStatsPublisher) release(key string, poller *statsPoller) {
	p.mu.Lock()
	defer p.mu.Unlock()

	poller.refs--
	if poller.refs > 0 {
		return
	}
	poller.cancel()
	// The entry may already have been replaced or removed by Stop/StopPublisher.
	if p.active[key] == poller {
		delete(p.active, key)
	}
}

// ActiveCount returns the number of running pollers.
func (p *QueryLogStatsPublisher) ActiveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

// Stop stops all publishers
func (p *QueryLogStatsPublisher) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for key, poller := range p.active {
		poller.cancel()
		delete(p.active, key)
	}
}

// StopPublisher stops a specific publisher for user+filter combination regardless of holders.
func (p *QueryLogStatsPublisher) StopPublisher(userID string, filterKey FilterKey) {
	key := fmt.Sprintf("%s:%s", userID, filterKey.Key())

	p.mu.Lock()
	defer p.mu.Unlock()

	if poller, exists := p.active[key]; exists {
		poller.cancel()
		delete(p.active, key)
	}
}

// runPublisher polls stats until ctx is cancelled.
//   - Relative ranges (RangePreset set) keep their width and slide to "now" on every tick.
//   - Absolute ranges that ended more than queryLogSettleDelay ago are closed: their
//     query_log counts cannot change, so they are fetched once and only the running
//     count (system.processes) is polled afterwards.
func (p *QueryLogStatsPublisher) runPublisher(ctx context.Context, userID string, filterKey FilterKey, filter repository.QueryLogFilter) {
	window := filter.To.Sub(filter.From)
	topic := QueryLogStatsTopic(userID, filterKey)

	var (
		cachedFinished, cachedFailed int64
		haveCached                   bool
	)

	tick := func() {
		current := filter
		if current.RangePreset != "" {
			current.To = time.Now().UTC().Truncate(time.Second)
			current.From = current.To.Add(-window)
		}
		closedRange := current.RangePreset == "" && time.Since(current.To) > queryLogSettleDelay

		queryCtx, cancel := context.WithTimeout(ctx, p.queryTimeout)
		defer cancel()

		stats := models.QueryLogStatsResponse{}
		running, err := p.source.GetRunningCount(queryCtx, current)
		if err == nil {
			stats.Running = running
			if closedRange && haveCached {
				stats.Finished, stats.Error = cachedFinished, cachedFailed
			} else {
				stats.Finished, stats.Error, err = p.source.GetLogCounts(queryCtx, current)
				if err == nil && closedRange {
					cachedFinished, cachedFailed, haveCached = stats.Finished, stats.Error, true
				}
			}
		}

		if ctx.Err() != nil {
			// Released while querying: nobody is listening any more.
			return
		}

		if err != nil && p.logger != nil {
			p.logger.Errorf("Failed to fetch query log stats for user %s: %v", userID, err)
		}

		p.broadcaster.Publish(Event{
			Topic:        topic,
			Payload:      stats,
			Err:          err,
			TargetUserID: userID,
			BroadcastAt:  time.Now().UTC(),
		})
	}

	tick()
	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// QueryLogStatsTopic returns a broadcaster topic for the user+filter stats stream
func QueryLogStatsTopic(userID string, filterKey FilterKey) string {
	return fmt.Sprintf("query-log-stats:%s:%s", userID, filterKey.Key())
}

// DecodeQueryLogStatsPayload converts the payload into a QueryLogStatsResponse pointer when possible
func DecodeQueryLogStatsPayload(event Event) (*models.QueryLogStatsResponse, bool) {
	payload := event.Payload
	if payload == nil {
		return nil, false
	}

	if statsPtr, ok := payload.(*models.QueryLogStatsResponse); ok {
		return statsPtr, true
	}

	if statsVal, ok := payload.(models.QueryLogStatsResponse); ok {
		return &statsVal, true
	}

	return nil, false
}
