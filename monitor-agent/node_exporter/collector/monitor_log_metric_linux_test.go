package collector

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-kit/kit/log"
)

func TestLogMetricConfigReportsInvalidPayloadAndCacheFailure(t *testing.T) {
	dir := t.TempDir()
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(workingDir) })
	previousLogger := monitorLogger
	InitMonitorLogger(log.NewNopLogger())
	t.Cleanup(func() { InitMonitorLogger(previousLogger) })

	send := func(payload string) logMetricNodeExporterResponse {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/log_metric/config", strings.NewReader(payload))
		recorder := httptest.NewRecorder()
		LogMetricMonitorHttpHandle(recorder, request)
		var response logMetricNodeExporterResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	if response := send("{"); response.Status != "ERROR" {
		t.Fatalf("invalid JSON response: %+v", response)
	}
	if response := send("[]"); response.Status != "ERROR" {
		t.Fatalf("missing cache directory response: %+v", response)
	}
	if err = os.Mkdir("data", 0700); err != nil {
		t.Fatal(err)
	}
	if response := send("[]"); response.Status != "OK" {
		t.Fatalf("valid configuration response: %+v", response)
	}
	if content, err := os.ReadFile(log_metricMonitorFilePath); err != nil || string(content) != "[]" {
		t.Fatalf("cached configuration: %s, %v", content, err)
	}
}

func TestLogMetricDisabledGroupStopsExportingCachedCodes(t *testing.T) {
	previous := logMetricMonitorMetrics
	t.Cleanup(func() { logMetricMonitorMetrics = previous })
	metric := &logMetricNeObj{Metric: "orders_req_count", AggType: "avg", LogParamName: "count",
		TagConfig: []*LogMetricConfigTag{{LogParamName: "code"}}}
	active := &logMetricGroupNeObj{LogMetricGroup: "active", MetricConfig: []*logMetricNeObj{metric}}
	disabled := &logMetricGroupNeObj{LogMetricGroup: "disabled", MetricConfig: []*logMetricNeObj{metric}}
	job := &logMetricMonitorNeObj{Path: "/orders.log", ServiceGroup: "orders", MetricGroupConfig: []*logMetricGroupNeObj{active}}
	values := make(map[string]*logMetricDisplayObj)
	calcMetricGroupFunc(job, active, []map[string]interface{}{{"code": "valid", "count": 1}}, values)
	calcMetricGroupFunc(job, disabled, []map[string]interface{}{{"code": "stale", "count": 1}}, values)
	logMetricMonitorMetrics = buildLogMetricDisplayMetrics(values, nil)
	logMetricMonitorMetrics = append(logMetricMonitorMetrics, &logMetricDisplayObj{Metric: "legacy"})

	pruneInactiveLogMetricGroups([]*logMetricMonitorNeObj{job})
	if len(logMetricMonitorMetrics) != 4 {
		t.Fatalf("expected only the active avg, sum, count and legacy series, got %d", len(logMetricMonitorMetrics))
	}
	for _, sample := range logMetricMonitorMetrics {
		if sample.Metric == metric.Metric && sample.Code != "valid" {
			t.Fatalf("disabled group's sample still exported: %+v", sample)
		}
	}
}
