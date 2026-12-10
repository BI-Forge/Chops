package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	apimodels "clickhouse-ops/internal/api/v1/models"
	"clickhouse-ops/internal/clickhouse"
	chmodels "clickhouse-ops/internal/clickhouse/models"
	"clickhouse-ops/internal/config"
	"clickhouse-ops/internal/logger"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	microsecondLayout = "2006-01-02T15:04:05.000000Z07:00"

	QueryLogSortTime     = "time"
	QueryLogSortMemory   = "memory"
	QueryLogSortDuration = "duration"
	QueryLogSortCPU      = "cpu"
	QueryLogOrderAsc     = "asc"
	QueryLogOrderDesc    = "desc"
)

// queryLogSortColumns maps API sort keys to ClickHouse columns (whitelist for ORDER BY).
var queryLogSortColumns = map[string]string{
	QueryLogSortTime:     "event_time",
	QueryLogSortMemory:   "memory_usage",
	QueryLogSortDuration: "query_duration_ms",
	QueryLogSortCPU:      "cpu_load",
}

// QueryLogFilter describes filters applied to system.query_log reads.
type QueryLogFilter struct {
	From        time.Time
	To          time.Time
	User        string
	Node        string
	Search      string
	Status      string // "completed", "failed", or empty for all
	Limit       int
	Offset      int
	RangePreset string
	Sort        string
	OrderDesc   bool
	// QueryIDs restricts rows to these query_id values (chart filter); empty means no restriction.
	QueryIDs []string
}

// ParseQueryLogSort maps API sort/order query params to a whitelist key and direction.
// Unknown sort falls back to time; any order other than asc is desc. Empty values are time DESC.
func ParseQueryLogSort(sort, order string) (string, bool) {
	sort = strings.ToLower(strings.TrimSpace(sort))
	if _, ok := queryLogSortColumns[sort]; !ok {
		sort = QueryLogSortTime
	}
	order = strings.ToLower(strings.TrimSpace(order))
	return sort, order != QueryLogOrderAsc
}

func queryLogOrderByClause(sort string, orderDesc bool) string {
	col, ok := queryLogSortColumns[sort]
	if !ok {
		sort = QueryLogSortTime
		col = queryLogSortColumns[QueryLogSortTime]
	}
	dir := "DESC"
	if !orderDesc {
		dir = "ASC"
	}
	if sort == QueryLogSortTime {
		return col + " " + dir + ", query_id"
	}
	return col + " " + dir + ", event_time DESC, query_id"
}

// chartSeriesMaxBucketsPerQuery caps per-row bucket expansion to avoid excessive memory in ClickHouse.
const chartSeriesMaxBucketsPerQuery = 4000

// sanitizeJSONFloat replaces NaN/Inf with 0 so encoding/json can serialize API payloads.
func sanitizeJSONFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// QueryLogRepository executes filtered reads against ClickHouse system.query_log.
type QueryLogRepository struct {
	manager        *clickhouse.Manager
	logger         *logger.Logger
	clusterName    string
	metricsSchemas map[string]bool // Set of metrics schemas to exclude from query log
}

// NewQueryLogRepository creates a repository backed by the shared ClickHouse manager.
func NewQueryLogRepository(cfg *config.Config, log *logger.Logger) (*QueryLogRepository, error) {
	manager := clickhouse.GetInstance()
	if manager == nil {
		return nil, fmt.Errorf("clickhouse manager not initialized")
	}

	cluster := ""
	metricsSchemas := make(map[string]bool)
	if cfg != nil {
		cluster = cfg.Database.ClickHouse.ClusterName
		// Collect all unique metrics schemas from nodes
		for _, node := range cfg.Database.ClickHouse.Nodes {
			schema := node.MetricsSchema
			if schema == "" {
				schema = "ops" // Default schema
			}
			metricsSchemas[schema] = true
		}
	}

	return &QueryLogRepository{
		manager:        manager,
		logger:         log,
		clusterName:    cluster,
		metricsSchemas: metricsSchemas,
	}, nil
}

// List returns paginated query log entries and the total count for the applied filters.
func (r *QueryLogRepository) List(ctx context.Context, filter QueryLogFilter) ([]chmodels.QueryLogEntry, int64, error) {
	conn, err := getConnection(filter.Node)
	if err != nil {
		return nil, 0, err
	}

	if err := checkTableExists(ctx, conn, "system.query_log"); err != nil {
		return nil, 0, err
	}

	whereClause, args := r.buildWhereClause(filter)
	sort := filter.Sort
	orderDesc := filter.OrderDesc
	if sort == "" {
		sort = QueryLogSortTime
		orderDesc = true
	}
	orderBy := queryLogOrderByClause(sort, orderDesc)

	dataQuery := fmt.Sprintf(`
SELECT
	event_time,
	event_time_microseconds,
	query_start_time,
	initial_user,
	user,
	query_id,
	query,
	query_kind,
	type,
	Settings,
	read_rows,
	read_bytes,
	written_rows,
	written_bytes,
	result_rows,
	result_bytes,
	memory_usage,
	query_duration_ms,
	exception_code,
	exception,
	client_hostname,
	databases,
	tables,
	ProfileEvents['UserTimeMicroseconds'] AS user_us,
	ProfileEvents['SystemTimeMicroseconds'] AS system_us,
	ProfileEvents['OSCPUVirtualTimeMicroseconds'] AS virt_us,
	ProfileEvents['OSCPUWaitMicroseconds'] AS wait_us,
	peak_threads_usage AS num_cores,
	query_duration_ms * 1000 AS real_us,
	ifNotFinite(
		(((user_us + system_us + virt_us) / (real_us * num_cores))
			+
		(wait_us / (real_us * num_cores))) * 100,
		0
	) AS cpu_load,
	hostName() AS node
FROM system.query_log
WHERE %s
ORDER BY %s
LIMIT ?
OFFSET ?`, whereClause, orderBy)

	argsWithPagination := append(append([]any{}, args...), filter.Limit, filter.Offset)

	rows, err := conn.Query(ctx, dataQuery, argsWithPagination...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to query ClickHouse: %w", err)
	}
	defer rows.Close()

	entries := make([]chmodels.QueryLogEntry, 0, filter.Limit)
	for rows.Next() {
		var (
			node                  string
			eventTime             time.Time
			eventTimeMicroseconds time.Time
			queryStartTime        time.Time
			initialUser           string
			user                  string
			queryID               string
			queryText             string
			queryKind             string
			queryType             string
			settings              map[string]string
			readRows              uint64
			readBytes             uint64
			writtenRows           uint64
			writtenBytes          uint64
			resultRows            uint64
			resultBytes           uint64
			memoryUsage           uint64 // UInt64 in system.query_log
			durationMs            uint64
			exceptionCode         int32
			exceptionText         string
			clientHostname        string
			databases             []string
			tables                []string
			userUs                uint64
			systemUs              uint64
			virtUs                uint64
			waitUs                uint64
			numCores              uint64
			realUs                uint64
			cpuLoad               float64
		)

		if err := rows.Scan(
			&eventTime,
			&eventTimeMicroseconds,
			&queryStartTime,
			&initialUser,
			&user,
			&queryID,
			&queryText,
			&queryKind,
			&queryType,
			&settings,
			&readRows,
			&readBytes,
			&writtenRows,
			&writtenBytes,
			&resultRows,
			&resultBytes,
			&memoryUsage,
			&durationMs,
			&exceptionCode,
			&exceptionText,
			&clientHostname,
			&databases,
			&tables,
			&userUs,
			&systemUs,
			&virtUs,
			&waitUs,
			&numCores,
			&realUs,
			&cpuLoad,
			&node,
		); err != nil {
			return nil, 0, fmt.Errorf("failed to scan query log row: %w", err)
		}

		// Convert settings map to JSON string
		settingsJSON := ""
		if len(settings) > 0 {
			settingsBytes, err := json.Marshal(settings)
			if err == nil {
				settingsJSON = string(settingsBytes)
			}
		}

		entry := chmodels.QueryLogEntry{
			Node:                  node,
			EventTime:             eventTime.UTC().Format(time.RFC3339),
			EventTimeMicroseconds: eventTimeMicroseconds.UTC().Format(microsecondLayout),
			QueryStartTime:        queryStartTime.UTC().Format(time.RFC3339),
			InitialUser:           initialUser,
			User:                  user,
			QueryID:               queryID,
			QueryKind:             queryKind,
			Type:                  queryType,
			Settings:              settingsJSON,
			QueryText:             queryText,
			ReadRows:              readRows,
			ReadBytes:             readBytes,
			WrittenRows:           writtenRows,
			WrittenBytes:          writtenBytes,
			ResultRows:            resultRows,
			ResultBytes:           resultBytes,
			MemoryUsage:           memoryUsage,
			DurationMs:            durationMs,
			ExceptionCode:         exceptionCode,
			Exception:             exceptionText,
			CPULoad:               sanitizeJSONFloat(cpuLoad),
			ClientHostname:        clientHostname,
			Databases:             databases,
			Tables:                tables,
		}

		entries = append(entries, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("query log iteration failed: %w", err)
	}

	total, err := r.count(ctx, filter, whereClause, args)
	if err != nil {
		return nil, 0, err
	}

	return entries, total, nil
}

func (r *QueryLogRepository) count(ctx context.Context, filter QueryLogFilter, whereClause string, args []any) (int64, error) {
	conn, err := getConnection(filter.Node)
	if err != nil {
		return 0, err
	}

	if err := checkTableExists(ctx, conn, "system.query_log"); err != nil {
		return 0, err
	}

	countQuery := fmt.Sprintf(`
SELECT count()
FROM system.query_log
WHERE %s`, whereClause)

	rows, err := conn.Query(ctx, countQuery, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to count query logs: %w", err)
	}
	defer rows.Close()

	var total uint64
	if rows.Next() {
		if err := rows.Scan(&total); err != nil {
			return 0, fmt.Errorf("failed to scan count: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("count iteration failed: %w", err)
	}

	return int64(total), nil
}

// GetStats returns query count statistics by status (running, finished, error).
func (r *QueryLogRepository) GetStats(ctx context.Context, filter QueryLogFilter) (apimodels.QueryLogStatsResponse, error) {
	running, err := r.GetRunningCount(ctx, filter)
	if err != nil {
		return apimodels.QueryLogStatsResponse{}, err
	}

	finished, failed, err := r.GetLogCounts(ctx, filter)
	if err != nil {
		return apimodels.QueryLogStatsResponse{}, err
	}

	return apimodels.QueryLogStatsResponse{
		Running:  running,
		Finished: finished,
		Error:    failed,
	}, nil
}

// GetRunningCount counts currently running queries from system.processes.
// Only user and search filters apply; the time range does not.
func (r *QueryLogRepository) GetRunningCount(ctx context.Context, filter QueryLogFilter) (int64, error) {
	conn, err := getConnection(filter.Node)
	if err != nil {
		return 0, err
	}

	if err := checkTableExists(ctx, conn, "system.processes"); err != nil {
		return 0, err
	}

	runningWhere, runningArgs := r.buildProcessesWhereClause(filter)
	runningQuery := fmt.Sprintf(`
SELECT count()
FROM system.processes
WHERE %s`, runningWhere)

	count, err := scanCount(ctx, conn, runningQuery, runningArgs)
	if err != nil {
		return 0, fmt.Errorf("failed to count running queries: %w", err)
	}
	return count, nil
}

// GetLogCounts counts finished and failed queries in system.query_log for the filter's time range.
func (r *QueryLogRepository) GetLogCounts(ctx context.Context, filter QueryLogFilter) (finished int64, failed int64, err error) {
	conn, err := getConnection(filter.Node)
	if err != nil {
		return 0, 0, err
	}

	if err := checkTableExists(ctx, conn, "system.query_log"); err != nil {
		return 0, 0, err
	}

	// Base WHERE clause for stats (without status filter, as we need all queries for stats)
	baseWhere, baseArgs := r.buildStatsWhereClause(filter)

	// Finished queries: QueryFinish with exception_code = 0 or NULL
	finishedQuery := fmt.Sprintf(`
SELECT count()
FROM system.query_log
WHERE type = 'QueryFinish'
	AND (exception_code = 0 OR exception_code IS NULL)
	AND %s`, baseWhere)

	// Error queries: exception_code != 0
	errorQuery := fmt.Sprintf(`
SELECT count()
FROM system.query_log
WHERE exception_code != 0
	AND %s`, baseWhere)

	finished, err = scanCount(ctx, conn, finishedQuery, baseArgs)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count finished queries: %w", err)
	}

	failed, err = scanCount(ctx, conn, errorQuery, baseArgs)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count error queries: %w", err)
	}

	return finished, failed, nil
}

// scanCount runs a single-value count() query.
func scanCount(ctx context.Context, conn driver.Conn, query string, args []any) (int64, error) {
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var count uint64
	if rows.Next() {
		if err := rows.Scan(&count); err != nil {
			return 0, err
		}
	}
	return int64(count), rows.Err()
}

func (r *QueryLogRepository) buildWhereClause(filter QueryLogFilter) (string, []any) {
	conditions := []string{
		"event_time >= ?", // Date From filter - filters by event_time column
		"event_time <= ?", // Date To filter - filters by event_time column
		"NOT has(databases, 'system')",
		"lower(query_kind) NOT IN ('show')",
		"type != 'QueryStart'",
	}

	args := []any{filter.From, filter.To}

	// Exclude queries to metrics schemas
	for schema := range r.metricsSchemas {
		conditions = append(conditions, fmt.Sprintf("NOT has(databases, '%s')", schema))
	}

	if filter.User != "" {
		conditions = append(conditions, "(initial_user = ? OR user = ?)")
		args = append(args, filter.User, filter.User)
	}

	if filter.Search != "" {
		conditions = append(conditions, "query LIKE ?")
		args = append(args, "%"+filter.Search+"%")
	}

	// Filter by status: failed (exception_code IS NOT NULL AND exception_code != 0) or completed (exception_code = 0 OR exception_code IS NULL)
	if filter.Status == "failed" {
		conditions = append(conditions, "exception_code != 0")
	} else if filter.Status == "completed" {
		conditions = append(conditions, "(exception_code = 0 OR exception_code IS NULL)")
		conditions = append(conditions, "type = 'QueryFinish'")
	}

	if len(filter.QueryIDs) > 0 {
		ph := strings.Repeat("?,", len(filter.QueryIDs))
		ph = strings.TrimSuffix(ph, ",")
		conditions = append(conditions, fmt.Sprintf("query_id IN (%s)", ph))
		for _, id := range filter.QueryIDs {
			args = append(args, id)
		}
	}

	return strings.Join(conditions, " AND "), args
}

// ChartSeriesPoint is one aggregated time bucket for CPU/memory charts (10s alignment, max load per bucket).
type ChartSeriesPoint struct {
	BucketMs int64
	MaxCPU   float64
	MaxMemMB float64
}

// ListChartSeries returns pre-aggregated max CPU % and max memory (MB) per 10s bucket for the Queries charts.
func (r *QueryLogRepository) ListChartSeries(ctx context.Context, filter QueryLogFilter) ([]ChartSeriesPoint, error) {
	conn, err := getConnection(filter.Node)
	if err != nil {
		return nil, err
	}

	if err := checkTableExists(ctx, conn, "system.query_log"); err != nil {
		return nil, err
	}

	whereClause, args := r.buildWhereClause(filter)

	dataQuery := fmt.Sprintf(`
SELECT
	bucket_ts_ms,
	max(cpu_pct) AS max_cpu,
	max(mem_mb) AS max_mem
FROM (
	SELECT
		arrayJoin(
			arraySlice(
				arrayMap(
					x -> toInt64(x) * 10000,
					range(
						toUInt64(intDiv(toUnixTimestamp64Milli(query_start_time), 10000)),
						toUInt64(intDiv(toUnixTimestamp64Milli(query_start_time) + toInt64(query_duration_ms), 10000) + 1)
					)
				),
				1,
				%d
			)
		) AS bucket_ts_ms,
		if(cpu_load > 1, cpu_load, cpu_load * 100) AS cpu_pct,
		memory_usage / 1048576. AS mem_mb
	FROM (
		SELECT
			query_start_time,
			query_duration_ms,
			memory_usage,
			ProfileEvents['UserTimeMicroseconds'] AS user_us,
			ProfileEvents['SystemTimeMicroseconds'] AS system_us,
			ProfileEvents['OSCPUVirtualTimeMicroseconds'] AS virt_us,
			ProfileEvents['OSCPUWaitMicroseconds'] AS wait_us,
			peak_threads_usage AS num_cores,
			query_duration_ms * 1000 AS real_us,
			(((user_us + system_us + virt_us) / (real_us * num_cores))
				+ (wait_us / (real_us * num_cores))) * 100 AS cpu_load
		FROM system.query_log
		WHERE %s
			AND query_duration_ms > 0
		) AS ql_inner
) AS ql_buckets
GROUP BY bucket_ts_ms
ORDER BY bucket_ts_ms`, chartSeriesMaxBucketsPerQuery, whereClause)

	rows, err := conn.Query(ctx, dataQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query chart series: %w", err)
	}
	defer rows.Close()

	out := make([]ChartSeriesPoint, 0, 256)
	for rows.Next() {
		var bucketMs int64
		var maxCPU, maxMem float64
		if err := rows.Scan(&bucketMs, &maxCPU, &maxMem); err != nil {
			return nil, fmt.Errorf("failed to scan chart series row: %w", err)
		}
		out = append(out, ChartSeriesPoint{
			BucketMs: bucketMs,
			MaxCPU:   sanitizeJSONFloat(maxCPU),
			MaxMemMB: sanitizeJSONFloat(maxMem),
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chart series iteration failed: %w", err)
	}

	return out, nil
}

// buildStatsWhereClause builds WHERE clause for stats queries (without type and status filters).
// Filters by event_time (Date Range, Date From, Date To filters affect counters here).
// Note: Node filtering is handled by connection selection, not WHERE clause.
func (r *QueryLogRepository) buildStatsWhereClause(filter QueryLogFilter) (string, []any) {
	conditions := []string{
		"event_time >= ?", // Date From filter
		"event_time <= ?", // Date To filter
		"NOT has(databases, 'system')",
		"lower(query_kind) NOT IN ('show')",
	}

	args := []any{filter.From, filter.To}

	// Exclude queries to metrics schemas
	for schema := range r.metricsSchemas {
		conditions = append(conditions, fmt.Sprintf("NOT has(databases, '%s')", schema))
	}

	if filter.User != "" {
		conditions = append(conditions, "(initial_user = ? OR user = ?)")
		args = append(args, filter.User, filter.User)
	}

	if filter.Search != "" {
		conditions = append(conditions, "query LIKE ?")
		args = append(args, "%"+filter.Search+"%")
	}

	return strings.Join(conditions, " AND "), args
}

// buildProcessesWhereClause builds WHERE clause for system.processes queries.
// For running queries, we only filter by user and search, not by time range,
// because running queries are current and don't have a completion time.
// Note: Node filtering is handled by connection selection, not WHERE clause.
func (r *QueryLogRepository) buildProcessesWhereClause(filter QueryLogFilter) (string, []any) {
	conditions := []string{}

	args := []any{}

	// Don't apply time filters to running queries - they are current queries
	// that may have started at any time. Only apply user and search filters.

	if filter.User != "" {
		conditions = append(conditions, "user = ?")
		args = append(args, filter.User)
	}

	if filter.Search != "" {
		conditions = append(conditions, "query LIKE ?")
		args = append(args, "%"+filter.Search+"%")
	}

	// If no conditions, return a condition that's always true
	if len(conditions) == 0 {
		return "1 = 1", args
	}

	return strings.Join(conditions, " AND "), args
}

// QueryLoadEntry represents CPU and memory load data for a query.
type QueryLoadEntry struct {
	EventTime      time.Time
	QueryStartTime time.Time
	QueryID        string
	User           string
	DurationMs     uint64
	MemoryUsage    uint64
	UserUs         uint64
	SystemUs       uint64
	VirtUs         uint64
	WaitUs         uint64
	NumCores       uint64
	RealUs         uint64
	CPULoad        float64
}

// GetLoadData returns CPU and memory load data for queries matching the filter (without pagination).
func (r *QueryLogRepository) GetLoadData(ctx context.Context, filter QueryLogFilter) ([]QueryLoadEntry, error) {
	conn, err := getConnection(filter.Node)
	if err != nil {
		return nil, err
	}

	if err := checkTableExists(ctx, conn, "system.query_log"); err != nil {
		return nil, err
	}

	whereClause, args := r.buildWhereClause(filter)

	loadQuery := fmt.Sprintf(`
SELECT
	event_time,
	query_start_time,
	query_id,
	user,
	query_duration_ms,
	memory_usage,
	ProfileEvents['UserTimeMicroseconds'] AS user_us,
	ProfileEvents['SystemTimeMicroseconds'] AS system_us,
	ProfileEvents['OSCPUVirtualTimeMicroseconds'] AS virt_us,
	ProfileEvents['OSCPUWaitMicroseconds'] AS wait_us,
	peak_threads_usage AS num_cores,
	query_duration_ms * 1000 AS real_us,
	(((user_us + system_us + virt_us) / (real_us * num_cores))
        +
    (wait_us / (real_us * num_cores))) * 100
     AS cpu_load
FROM system.query_log
WHERE %s
ORDER BY event_time DESC`, whereClause)

	rows, err := conn.Query(ctx, loadQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query load data: %w", err)
	}
	defer rows.Close()

	entries := make([]QueryLoadEntry, 0)
	for rows.Next() {
		var (
			eventTime      time.Time
			queryStartTime time.Time
			queryID        string
			user           string
			durationMs     uint64
			memoryUsage    uint64
			userUs         uint64
			systemUs       uint64
			virtUs         uint64
			waitUs         uint64
			numCores       uint64
			realUs         uint64
			cpuLoad        float64
		)

		if err := rows.Scan(
			&eventTime,
			&queryStartTime,
			&queryID,
			&user,
			&durationMs,
			&memoryUsage,
			&userUs,
			&systemUs,
			&virtUs,
			&waitUs,
			&numCores,
			&realUs,
			&cpuLoad,
		); err != nil {
			return nil, fmt.Errorf("failed to scan load data row: %w", err)
		}

		entry := QueryLoadEntry{
			EventTime:      eventTime,
			QueryStartTime: queryStartTime,
			QueryID:        queryID,
			User:           user,
			DurationMs:     durationMs,
			MemoryUsage:    memoryUsage,
			UserUs:         userUs,
			SystemUs:       systemUs,
			VirtUs:         virtUs,
			WaitUs:         waitUs,
			NumCores:       numCores,
			RealUs:         realUs,
			CPULoad:        sanitizeJSONFloat(cpuLoad),
		}

		entries = append(entries, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load data iteration failed: %w", err)
	}

	return entries, nil
}
