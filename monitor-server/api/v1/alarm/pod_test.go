package alarm

import (
	"testing"

	m "github.com/WeBankPartners/open-monitor/monitor-server/models"
)

func TestPodRecoveryAfterRemoval(t *testing.T) {
	s := &m.AlarmStrategyMetricObj{Metric: "pod_cpu_used_percent__pod", MetricType: "pod", MetricExpr: `cpu{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster"}`, MetricName: "pod_cpu_used_percent"}
	event := &m.AMRespAlert{Status: "resolved", Labels: map[string]string{"k8s_cluster": "k8s_cluster_1", "e_guid": "removed_pod", "pod": "db-0", "namespace": "blue", "uid": "old"}}
	result, err := getNewAlarmEndpoint(event, s)
	if err != nil || result.Guid != "removed_pod" {
		t.Fatal(result, err)
	}
	tags, err := getNewAlarmTags(event)
	if err != nil || tags == "" {
		t.Fatal(tags, err)
	}
	event.Labels["uid"] = "new"
	if next, _ := getNewAlarmTags(event); next == tags {
		t.Fatal("same key after a replacement")
	}
	event.Status = "firing"
	delete(event.Labels, "pod")
	delete(event.Labels, "k8s_cluster")
	if _, err = getNewAlarmEndpoint(event, s); err == nil {
		t.Fatal("accepted missing Pod")
	}
}
