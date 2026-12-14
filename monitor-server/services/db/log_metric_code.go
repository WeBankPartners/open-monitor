package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/services/datasource"
)

const (
	businessCodeRecentSeconds = 60
	businessCodeStepSeconds   = 10
	businessCodeHistoryDays   = 8
	codeHistoryDay            = 24 * time.Hour
)

var (
	ErrLogMetricCodePreviewChanged  = errors.New("expired codes changed, refresh the preview")
	ErrLogMetricCodeCleanupDisabled = errors.New("local Prometheus code cleanup is disabled")
)

type logMetricCodeRow struct {
	Code    string `json:"code"`
	Current bool   `json:"current"`
	Expired bool   `json:"expired"`
}

type logMetricCodePreview struct {
	MetricKeys     []string           `json:"metric_keys"`
	Metric         string             `json:"metric"`
	Rows           []logMetricCodeRow `json:"rows"`
	CurrentCount   int                `json:"current_count"`
	ExpiredCount   int                `json:"expired_count"`
	GuardCodes     []string           `json:"guard_codes"`
	Threshold      int                `json:"threshold"`
	HistoryDays    int                `json:"history_days"`
	CleanupEnabled bool               `json:"cleanup_enabled"`
	PreviewToken   string             `json:"preview_token"`
}

type logMetricCodeScope struct {
	ServiceGroup string
	LogPath      string
	Metric       string
}

func businessConfigMaxCodeCount() int {
	maxCount, _ := strconv.Atoi(os.Getenv("MONITOR_BUSINESS_CONFIG_MAX_CODE_COUNT"))
	if maxCount == 0 {
		return 1000
	}
	return maxCount
}

func GetLogMetricCodePreview(ctx context.Context, group, metric string, days int) (*logMetricCodePreview, error) {
	preview, _, _, err := buildLogMetricCodePreview(ctx, group, metric, days, time.Now().Truncate(time.Second))
	return preview, err
}

func CleanupExpiredLogMetricCodes(ctx context.Context, group, metric string, days int, token string) (int, error) {
	if !datasource.LogMetricCodeCleanupEnabled() {
		return 0, ErrLogMetricCodeCleanupDisabled
	}
	now := time.Now().Truncate(time.Second)
	preview, scope, expired, err := buildLogMetricCodePreview(ctx, group, metric, days, now)
	if err != nil {
		return 0, err
	}
	if token != preview.PreviewToken || len(expired) == 0 {
		return 0, ErrLogMetricCodePreviewChanged
	}
	for i, code := range expired {
		expired[i] = regexp.QuoteMeta(code)
	}
	selector := fmt.Sprintf(`node_log_metric_monitor_value{service_group=%q,path=%q,key=%q,code=~%q}`, scope.ServiceGroup, scope.LogPath, scope.Metric, strings.Join(expired, "|"))
	if err := datasource.DeleteLogMetricCodeSamples(ctx, selector, now.Add(-time.Duration(days)*codeHistoryDay)); err != nil {
		return 0, err
	}
	return len(expired), nil
}

func buildLogMetricCodePreview(ctx context.Context, group, metric string, days int, now time.Time) (*logMetricCodePreview, logMetricCodeScope, []string, error) {
	var scopes []logMetricCodeScope
	var scope logMetricCodeScope
	if days != 3 && days != 7 {
		return nil, scope, nil, fmt.Errorf("code expiration must be 3 or 7 days")
	}
	err := x.SQL(`select distinct lmm.service_group, lmm.log_path, m.metric
		from log_metric_group lmg join log_metric_monitor lmm on lmm.guid=lmg.log_metric_monitor
		join metric m on m.log_metric_group=lmg.guid
		where lmg.guid=? order by m.metric`, group).Find(&scopes)
	if err != nil {
		return nil, scope, nil, err
	}
	preview := &logMetricCodePreview{MetricKeys: []string{}, Rows: []logMetricCodeRow{}, HistoryDays: businessCodeHistoryDays,
		Threshold: businessConfigMaxCodeCount(), CleanupEnabled: datasource.LogMetricCodeCleanupEnabled()}
	if len(scopes) == 0 && metric == "" {
		return preview, scope, nil, nil
	}
	if metric == "" {
		metric = scopes[0].Metric
		for _, candidate := range scopes {
			if strings.HasSuffix(candidate.Metric, "_req_count") {
				metric = candidate.Metric
				break
			}
		}
	}
	for _, candidate := range scopes {
		preview.MetricKeys = append(preview.MetricKeys, candidate.Metric)
		if candidate.Metric == metric {
			scope = candidate
		}
	}
	if scope.Metric == "" || scope.ServiceGroup == "" || scope.LogPath == "" {
		return nil, scope, nil, fmt.Errorf("metric does not belong to this business configuration")
	}
	preview.Metric = scope.Metric
	current, guardCodes, err := currentLogMetricCodes(ctx, scope, now)
	if err != nil {
		return nil, scope, nil, err
	}
	preview.CurrentCount = len(current)
	preview.GuardCodes = guardCodes

	selector := fmt.Sprintf(`node_log_metric_monitor_value{service_group=%q,path=%q,key=%q,code!=""}`, scope.ServiceGroup, scope.LogPath, scope.Metric)
	// Query daily windows to bound the number of samples Prometheus loads per query.
	recent, older := make(map[string]bool), make(map[string]bool)
	for day := 0; day < businessCodeHistoryDays; day++ {
		rows, err := datasource.QueryLogMetricCodes(ctx, selector, now.Add(-time.Duration(day)*codeHistoryDay), codeHistoryDay)
		if err != nil {
			return nil, scope, nil, err
		}
		codes := older
		if day < days {
			codes = recent
		}
		for _, row := range rows {
			if code := row.Metric["code"]; code != "" {
				codes[code] = true
			}
		}
	}
	for code := range current {
		recent[code] = true
	}
	for code := range recent {
		preview.Rows = append(preview.Rows, logMetricCodeRow{Code: code, Current: current[code]})
	}
	var expired []string
	for code := range older {
		if !recent[code] {
			expired = append(expired, code)
			preview.Rows = append(preview.Rows, logMetricCodeRow{Code: code, Expired: true})
		}
	}
	sort.Strings(expired)
	sort.Slice(preview.Rows, func(i, j int) bool { return preview.Rows[i].Code < preview.Rows[j].Code })
	preview.ExpiredCount = len(expired)
	encoded, err := json.Marshal([]interface{}{group, scope, days, expired})
	if err != nil {
		return nil, scope, nil, err
	}
	preview.PreviewToken = fmt.Sprintf("%x", sha256.Sum256(encoded))
	return preview, scope, expired, nil
}

func currentLogMetricCodes(ctx context.Context, scope logMetricCodeScope, now time.Time) (map[string]bool, []string, error) {
	guarded := strings.HasSuffix(scope.Metric, "_req_count")
	selector := fmt.Sprintf(`node_log_metric_monitor_value{service_group=%q,path=%q,key=%q,code!=""}`, scope.ServiceGroup, scope.LogPath, scope.Metric)
	if guarded {
		selector = fmt.Sprintf(`node_log_metric_monitor_value{key=%q,code!=""}`, scope.Metric)
	}
	query := fmt.Sprintf("group by (service_group,path,code) (%s)", selector)
	data, err := datasource.QueryPrometheusRangeContext(ctx, query, now.Unix()-businessCodeRecentSeconds, now.Unix(), businessCodeStepSeconds)
	if err != nil {
		return nil, nil, err
	}
	current, guard := make(map[string]bool), make(map[string]bool)
	groups := make(map[string]bool)
	if guarded {
		serviceGroups, err := GetLogMetricMonitorServiceGroups()
		if err != nil {
			return nil, nil, err
		}
		for _, group := range serviceGroups {
			groups[group] = true
		}
	}
	for _, row := range data.Result {
		code := row.Metric["code"]
		if code == "" {
			continue
		}
		if row.Metric["service_group"] == scope.ServiceGroup && row.Metric["path"] == scope.LogPath {
			current[code] = true
		}
		if groups[row.Metric["service_group"]] {
			guard[code] = true
		}
	}
	if guarded {
		codes := make([]string, 0, len(guard))
		for code := range guard {
			codes = append(codes, code)
		}
		sort.Strings(codes)
		return current, codes, nil
	}
	return current, nil, nil
}
