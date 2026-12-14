package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/models"
)

// QueryLogMetricCodes returns distinct code labels with real samples in the specified interval.
func QueryLogMetricCodes(ctx context.Context, selector string, end time.Time, duration time.Duration) ([]models.PrometheusResult, error) {
	query := fmt.Sprintf("group by (code) (count_over_time(%s[%ds]))", selector, int64(duration/time.Second))
	values := url.Values{"query": {query}, "time": {strconv.FormatInt(end.Unix(), 10)}}
	resp, err := logMetricPrometheusRequest(ctx, http.MethodGet, "/api/v1/query?"+values.Encode(), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var data struct {
		models.PrometheusResponse
		Warnings []string `json:"warnings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	if data.Status != "success" || data.Data.ResultType != "vector" {
		return nil, fmt.Errorf("unexpected Prometheus code query result: %s, %s", data.Status, data.Data.ResultType)
	}
	if len(data.Warnings) > 0 {
		return nil, fmt.Errorf("Prometheus code query returned warnings: %s", strings.Join(data.Warnings, ", "))
	}
	return data.Data.Result, nil
}

func LogMetricCodeCleanupEnabled() bool {
	host, _, err := net.SplitHostPort(promDS.Host)
	return os.Getenv("MONITOR_BUSINESS_CONFIG_CODE_CLEANUP_ENABLE") == "true" && err == nil && net.ParseIP(host).IsLoopback()
}

func DeleteLogMetricCodeSamples(ctx context.Context, selector string, cutoff time.Time) error {
	if !LogMetricCodeCleanupEnabled() {
		return fmt.Errorf("local Prometheus code cleanup is disabled")
	}
	values := url.Values{"match[]": {selector}, "end": {strconv.FormatInt(cutoff.Unix(), 10)}}
	resp, err := logMetricPrometheusRequest(ctx, http.MethodPost, "/api/v1/admin/tsdb/delete_series", values)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected Prometheus delete_series response: %d", resp.StatusCode)
	}
	return nil
}

func logMetricPrometheusRequest(ctx context.Context, method, path string, values url.Values) (*http.Response, error) {
	if promDS.DataSource == nil {
		return nil, fmt.Errorf("Prometheus datasource is unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+promDS.Host+path, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, err
	}
	if values != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client, err := promDS.DataSource.GetHttpClient()
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		resp.Body.Close()
		return nil, fmt.Errorf("Prometheus %s returned HTTP %d", req.URL.Path, resp.StatusCode)
	}
	return resp, nil
}
