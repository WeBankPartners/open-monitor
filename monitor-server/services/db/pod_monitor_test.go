package db

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	m "github.com/WeBankPartners/open-monitor/monitor-server/models"
	"github.com/WeBankPartners/open-monitor/monitor-server/services/datasource"
	"gopkg.in/yaml.v2"
	"xorm.io/xorm"
)

func TestPodAlertIdentity(t *testing.T) {
	for _, tc := range []struct {
		metric, endpoint, tags, pod string
		affected                    bool
	}{
		{"pod_cpu_used_percent", "eg__default_pod_group", "", "", true},
		{"pod_mem_used_percent", "eg__default_pod_group", "pod:web-0", "web-0", true},
		{"k8s_pod_failed", "k8s_cluster_2", "namespace:a^pod:web-0^uid:u", "web-0", true},
		{"k8s_pvc_pending", "k8s_cluster_2", "pod:web-0", "", false},
		{"k8s_node_pressure", "k8s_cluster_2", "pod:web-0", "", false},
		{"cpu_used_percent", "node_host", "pod:web-0", "", false},
		{"pod_cpu_used_percent", "node_host", "pod:web-0", "", false},
		{"log_monitor", "agent_pod", "pod:web-0", "", false},
	} {
		a := &m.AlarmProblemQuery{SMetric: tc.metric, Endpoint: tc.endpoint, Tags: tc.tags}
		c := alarmPodContext(a)
		if (c != nil) != tc.affected || (c != nil && c.Pod != tc.pod) {
			t.Errorf("%+v => %+v", tc, c)
		}
		a.EndpointTags = "ac_1"
		if alarmPodContext(a) != nil {
			t.Fatal("compound alarm changed")
		}
	}
}

func TestPodHealthScope(t *testing.T) {
	template := `max by(e_guid,namespace,pod,uid)(kube_pod_status_phase{e_guid="$guid"}) unless on(e_guid,namespace,pod,uid) kube_pod_deletion_timestamp{e_guid="$guid"}`
	q, filters, err := podHealthExpr(template, "k8s_cluster_23", []*m.TagDto{
		{TagName: "pod", TagValue: []string{"name.1", "name.2"}}, {TagName: "namespace", TagValue: []string{"apps"}},
		{TagName: "container", TagValue: []string{"sidecar"}}, {TagName: "job", TagValue: []string{"other"}}})
	if err != nil || strings.Count(q, `e_guid="k8s_cluster_23",pod=~"name\\.1|name\\.2",namespace="apps"`) != 2 || strings.Contains(q, "container") || strings.Contains(q, "other") {
		t.Fatal(q, err)
	}
	if len(filters) != 2 || filterByTagValues(`pod="name.1"`, filters) || !filterByTagValues(`pod="name.1",namespace="apps"`, filters) {
		t.Fatal("archive filters did not match live filters")
	}
	if _, _, err := podHealthExpr(template, "other_host", nil); err == nil {
		t.Fatal("non-cluster target")
	}
}

func TestPodEmptyGroupAndNonPodRules(t *testing.T) {
	pod := &m.AlarmStrategyMetricObj{MetricType: "pod", Metric: "pod_cpu_used_percent__pod", MetricName: "pod_cpu_used_percent", MetricExpr: `cpu{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster"}`, Condition: ">=85"}
	normal := &m.AlarmStrategyMetricObj{MetricType: "host", Metric: "cpu_used_percent__host", MetricExpr: `cpu{e_guid="$guid"}`, Condition: ">=80"}
	got, err := buildScopedRules("mixed", nil, []*m.AlarmStrategyMetricObj{pod, normal}, "id", "", "", "", "")
	if err != nil || len(got.Rules) != 1 || got.Rules[0].Expr != `(cpu{e_guid="id"}) >= 80` {
		t.Fatalf("%+v, %v", got, err)
	}
}

// Use only an isolated DB initialized with the packaged schema and seed.
func TestPodMonitorMySQL(t *testing.T) {
	dsn := os.Getenv("MONITOR_KUBERNETES_LOG_TEST_DSN")
	if dsn == "" {
		t.Skip("MONITOR_KUBERNETES_LOG_TEST_DSN is not set")
	}
	database, err := xorm.NewEngine("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	old := x
	x = database
	defer func() { x = old; database.Close() }()
	exec := func(sql string, args ...interface{}) {
		t.Helper()
		if _, err := database.Exec(append([]interface{}{sql}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	exec("insert into kubernetes_cluster(id,cluster_name,api_server,guid) values (91000001,'pod-test','localhost:1234','pod-test')")
	defer exec("delete from kubernetes_cluster where id=91000001")
	const cluster = "k8s_cluster_91000001"
	var endpoints []*m.EndpointNewTable
	for _, ns := range []string{"blue", "green"} {
		id := "test_" + ns + "_pod"
		exec("insert into endpoint(guid,name,export_type,ip) values (?,'db-0','pod',?)", id, ns)
		defer exec("delete from endpoint where guid=?", id)
		exec("insert into kubernetes_log_pod(endpoint_guid,cluster_id,namespace,pod_uid,workload_id,address) values (?,91000001,?,?,?,?)", id, ns, ns+"-uid", "db", "localhost")
		defer exec("delete from kubernetes_log_pod where endpoint_guid=?", id)
		endpoints = append(endpoints, &m.EndpointNewTable{Guid: id, Name: "db-0", MonitorType: "pod"})
	}
	strategies, _, err := getAlarmStrategyWithExprNew(kubernetesPodGroup)
	if err != nil || len(strategies) != 2 {
		t.Fatalf("pod strategies: %d %v", len(strategies), err)
	}
	rules, err := buildScopedRules("pod", endpoints, strategies, "", "", "", "", "")
	if err != nil || len(rules.Rules) != 4 {
		t.Fatalf("rules: %d %v", len(rules.Rules), err)
	}
	var chartCount int
	if _, err := x.SQL(`select count(*) from chart c join panel p on p.chart_group=c.group_id
		join dashboard d on d.panels_group=p.group_id where d.dashboard_type='pod' and p.service_group is null
		and c.title='pod.memory' and c.metric='pod_mem_working_set_mib' and c.unit='MiB'`).Get(&chartCount); err != nil || chartCount != 1 {
		t.Fatalf("default pod.memory chart: %d, %v", chartCount, err)
	}
	memory, err := PodChart("pod_mem_working_set_mib", "pod", "test_green_pod", nil)
	if err != nil || memory == nil {
		t.Fatalf("working set query: %v, %v", memory, err)
	}
	checkPodPrometheus(t, rules, memory.PromQ)
	for _, r := range rules.Rules {
		ns := r.Labels["namespace"]
		if !strings.Contains(r.Expr, `namespace="`+ns+`"`) || !strings.Contains(r.Expr, `job="k8s-cadvisor-pod-test"`) || strings.Contains(r.Expr, "$") || r.Labels["e_guid"] != "test_"+ns+"_pod" || r.Labels["uid"] != ns+"-uid" || r.Labels["k8s_cluster"] != cluster {
			t.Fatalf("wrong scope %+v", r)
		}
	}
	for _, metric := range []string{"pod_cpu_used_percent", "pod_mem_used_percent", "pod_mem_working_set_mib", "k8s_pod_not_ready", "k8s_pod_pending", "k8s_pod_failed", "k8s_pod_image_pull_error", "k8s_pod_crash_loop", "k8s_pod_container_restarts_15m"} {
		q, err := PodChart(metric, "pod", "test_blue_pod", nil)
		if err != nil || q == nil || !strings.Contains(q.PromQ, `namespace="blue"`) || !strings.Contains(q.PromQ, `pod="db-0"`) || strings.Contains(q.PromQ, "$") {
			t.Fatalf("%s: %+v %v", metric, q, err)
		}
		if m.IsPodHealthMetric(metric) && (q.Endpoint[0] != cluster || !strings.Contains(q.PromQ, `uid="blue-uid"`)) {
			t.Fatal(q)
		}
		if metric == "pod_mem_used_percent" && (!strings.Contains(q.PromQ, "container_spec_memory_limit_bytes") || strings.Contains(q.PromQ, "max_usage_bytes")) {
			t.Fatal(q.PromQ)
		}
		if m.IsPodResourceMetric(metric) {
			key := datasource.GetSerialName(q, map[string]string{"namespace": "blue", "pod": "db-0", "job": "k8s-cadvisor-pod-test"}, 1, true)
			if key != metric+":test_blue_pod{pod=db-0}" {
				t.Fatal("saved series key changed", key)
			}
		}
		if text := datasource.PodSeriesDisplay(q, map[string]string{"namespace": "blue", "pod": "db-0"}); !strings.Contains(text, "db-0") || !strings.Contains(text, "pod-test/blue") {
			t.Fatal(text)
		}
	}
	ksm, _, err := getAlarmStrategyWithExprNew(kubernetesClusterEndpointGroup)
	if err != nil || len(ksm) != 19 {
		t.Fatal(len(ksm), err)
	}
	want := buildRuleFileContentNew("ksm", cluster, "", "", "", "", copyStrategyListNew(ksm))
	got, err := buildScopedRules("ksm", nil, copyStrategyListNew(ksm), cluster, "", "", "", "")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("cluster rules changed", err)
	}
	rows := []*m.AlarmProblemQuery{
		{Endpoint: cluster, SMetric: "k8s_pod_failed", Tags: "pod:db-0^namespace:blue^uid:blue-uid"},
		{Endpoint: cluster, SMetric: "k8s_pod_failed", Tags: "pod:db-0^namespace:blue^uid:removed"},
		{Endpoint: cluster, SMetric: "k8s_pod_failed", Tags: "pod:db-0^namespace:green^uid:green-uid"},
	}
	selected := filterPodAlarms(rows, &m.PodContext{ClusterGuid: cluster, Namespace: "blue", Pod: "db-0"})
	enrichPodAlarms(selected)
	if len(selected) != 2 || selected[0].PodContext.PodEndpointGuid != "test_blue_pod" || selected[1].PodContext.PodEndpointGuid != "" || selected[1].PodContext.ClusterName != "pod-test" {
		t.Fatalf("wrong Pod selection %+v %+v", rows[0].PodContext, rows[1].PodContext)
	}
	const legacy = "eg__test_cluster_pod_group"
	const insert = "insert into alarm(strategy_id,endpoint,status,s_metric,s_cond,s_last,s_priority,tags,start,alarm_strategy) values(0,?,'firing',?,'>80','1m','high',?,now(),?)"
	exec(insert, legacy, "pod_cpu_used_percent", "pod:another", "old_23")
	defer exec("delete from alarm where endpoint=?", legacy)
	match, err := GetAlarmObj(&m.AlarmTable{Endpoint: legacy, SMetric: "pod_cpu_used_percent", AlarmStrategy: "old_23", Status: "firing"})
	if err != nil || match.Id != 0 {
		t.Fatal("empty recovery matched a tagged Pod", match.Id, err)
	}
	exec(insert, legacy, "pod_cpu_used_percent", "", "old_23")
	match, err = GetAlarmObj(&m.AlarmTable{Endpoint: legacy, SMetric: "pod_cpu_used_percent", AlarmStrategy: "old_23", Status: "firing"})
	if err != nil || match.Id == 0 || match.Tags != "" {
		t.Fatal("empty recovery missed legacy row", match.Id, err)
	}
	defer exec("delete from alarm where endpoint=?", cluster)
	for _, ns := range []string{"blue", "green"} {
		exec(insert, cluster, "k8s_pod_failed", "namespace:"+ns+"^pod:db-0^uid:"+ns+"-uid", "strategy_k8s_pod_failed")
	}
	filter := &m.PodContext{ClusterGuid: cluster, Namespace: "blue", Pod: "db-0", UID: "blue-uid"}
	err, alarms := GetAlarms(m.QueryAlarmCondition{AlarmTable: m.AlarmTable{Endpoint: cluster}, PodFilter: filter})
	if err != nil || len(alarms) != 1 || alarms[0].EndpointGuid != cluster || alarms[0].PodContext.PodEndpointGuid != "test_blue_pod" {
		t.Fatalf("current alarms: %v, %v", alarms, err)
	}
	err, history := QueryAlarmBySql("select * from alarm where endpoint=? order by id desc", []interface{}{cluster}, m.CustomAlarmQueryParam{PodFilter: filter}, &m.PageInfo{StartIndex: 1, PageSize: 1})
	if err != nil || history.Page.TotalRows != 1 || history.High != 1 || len(history.Data) != 1 || history.Data[0].PodContext.Namespace != "blue" {
		t.Fatalf("history: %+v %v", history, err)
	}

}

// Optional promtool validation checks the generated YAML, not an independent
// copy of the formulas. Include aggregate, pause and other-namespace series.
func checkPodPrometheus(t *testing.T, group m.RFGroup, workingSet string) {
	t.Helper()
	tool, err := exec.LookPath("promtool")
	if err != nil {
		t.Log("promtool not installed")
		return
	}
	dir := t.TempDir()
	body, err := yaml.Marshal(m.RuleFile{Groups: []*m.RFGroup{&group}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "rules.yml"), body, 0600); err != nil {
		t.Fatal(err)
	}
	test := `rule_files: [rules.yml]
evaluation_interval: 30s
tests:
- interval: 30s
  input_series:
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="blue",pod="db-0",container="app"}'
    values: '90+0x10'
  - series: 'container_spec_memory_limit_bytes{job="k8s-cadvisor-pod-test",namespace="blue",pod="db-0",container="app"}'
    values: '100+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="blue",pod="db-0",container="sandbox"}'
    values: '1000+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="blue",pod="db-0"}'
    values: '1000+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="app"}'
    values: '1048576+0x10'
  - series: 'container_spec_memory_limit_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="app"}'
    values: '1048576+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="POD"}'
    values: '4096+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="sandbox"}'
    values: '4096+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0"}'
    values: '4096+0x10'
  - series: 'container_memory_working_set_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="sidecar"}'
    values: '524288+0x10'
  - series: 'container_spec_memory_limit_bytes{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="sidecar"}'
    values: '0+0x10'
  - series: 'container_cpu_usage_seconds_total{job="k8s-cadvisor-pod-test",namespace="blue",pod="db-0"}'
    values: '0+30x10'
  - series: 'container_cpu_usage_seconds_total{job="k8s-cadvisor-pod-test",namespace="blue",pod="db-0",container="app"}'
    values: '0+15x10'
  - series: 'container_cpu_usage_seconds_total{job="k8s-cadvisor-pod-test"}'
    values: '0+90x10'
  - series: 'container_cpu_usage_seconds_total{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0",container="app"}'
    values: '0+30x10'
  promql_expr_test:
  - expr: '` + workingSet + `'
    eval_time: 4m
    exp_samples:
    - labels: '{job="k8s-cadvisor-pod-test",namespace="green",pod="db-0"}'
      value: 1.5
  - expr: 'count(ALERTS{alertstate="firing",strategy_guid="old_23",namespace="green",pod="db-0",e_guid="test_green_pod"})'
    eval_time: 4m
    exp_samples:
    - labels: '{}'
      value: 1
  - expr: 'count(ALERTS{alertstate="firing",strategy_guid="old_24",namespace="blue",pod="db-0",e_guid="test_blue_pod",uid="blue-uid"})'
    eval_time: 4m
    exp_samples:
    - labels: '{}'
      value: 1
  - expr: 'ALERTS{strategy_guid="old_24",namespace="green"}'
    eval_time: 4m
    exp_samples: []
  - expr: 'ALERTS{strategy_guid="old_23",namespace="blue"}'
    eval_time: 4m
    exp_samples: []
`
	path := filepath.Join(dir, "test.yml")
	if err = os.WriteFile(path, []byte(test), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(tool, "test", "rules", path)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("promtool: %v %s", err, out)
	}
}
