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
