package db

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WeBankPartners/open-monitor/monitor-server/models"
	"xorm.io/xorm"
)

func TestKubernetesStateMetricsFileDiscovery(t *testing.T) {
	for _, invalid := range []string{"localhost:9090/metrics", "ftp://example.com/metrics", "http://user@example.com/metrics", "http://example.com:65536/metrics", "http://example.com/metrics?q=1"} {
		if _, err := normalizeKubeStateMetricsURL(&invalid); err == nil {
			t.Errorf("accepted invalid URL %q", invalid)
		}
	}
	dir := t.TempDir()
	clusters := []*models.KubernetesClusterTable{
		{Id: 1, ClusterName: "existing"},
		{Id: 2, ClusterName: "first", KubeStateMetricsURL: "http://10.4.20.3:31980/metrics"},
		{Id: 3, ClusterName: "second", KubeStateMetricsURL: "https://[2001:db8::1]/state/metrics"},
	}
	checkTargets := func(expected []models.FileSdObj) {
		t.Helper()
		if err := writeKubernetesStateMetricsTargets(dir, clusters); err != nil {
			t.Fatal(err)
		}
		contents, err := os.ReadFile(filepath.Join(dir, kubernetesStateMetricsTargetFile))
		if err != nil {
			t.Fatal(err)
		}
		expectedJSON, err := json.Marshal(expected)
		if err != nil {
			t.Fatal(err)
		}
		if string(contents) != string(expectedJSON) {
			t.Fatalf("file SD: got %s, want %s", contents, expectedJSON)
		}
	}
	checkTargets([]models.FileSdObj{
		{Targets: []string{"10.4.20.3:31980"}, Labels: models.FileSdLabel{EGuid: "k8s_cluster_2", Scheme: "http", MetricsPath: "/metrics"}},
		{Targets: []string{"[2001:db8::1]:443"}, Labels: models.FileSdLabel{EGuid: "k8s_cluster_3", Scheme: "https", MetricsPath: "/state/metrics"}},
	})
	clusters[1].ClusterName = "renamed"
	clusters[1].KubeStateMetricsURL = "http://exporter.example"
	clusters[2].KubeStateMetricsURL = ""
	checkTargets([]models.FileSdObj{
		{Targets: []string{"exporter.example:80"}, Labels: models.FileSdLabel{EGuid: "k8s_cluster_2", Scheme: "http", MetricsPath: "/metrics"}},
	})
	clusters = nil
	checkTargets([]models.FileSdObj{})
}

func TestKubernetesClusterPrometheusConfiguration(t *testing.T) {
	const config = "scrape_configs:\n#Kubernetes_start\n#Kubernetes_end\n#Snmp_start\n#Snmp_end\n"
	template, err := os.ReadFile("../../../build/conf/kubernetes_prometheus.tpl")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	clusters := []*models.KubernetesClusterTable{
		{Id: 8, ClusterName: "first", ApiServer: "10.0.0.1:6443"},
		{Id: 9, ClusterName: "second", ApiServer: "10.0.0.2:6443"},
	}
	configured, err := renderKubernetesPrometheusConfig(config, string(template), dir, clusters)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(configured, kubernetesStateMetricsJob) != 1 || strings.Count(configured, "target_label: e_guid") != 2 ||
		!strings.Contains(configured, "'k8s_cluster_8'") || !strings.Contains(configured, "'k8s_cluster_9'") || strings.Contains(configured, "{{") {
		t.Fatalf("unexpected Kubernetes config:\n%s", configured)
	}
	empty, err := renderKubernetesPrometheusConfig(configured, string(template), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(empty, "k8s-kubelet-") || strings.Contains(empty, "k8s-cadvisor-") ||
		!strings.Contains(empty, kubernetesStateMetricsJob) || !strings.Contains(empty, "#Snmp_start\n#Snmp_end") {
		t.Fatalf("unexpected configuration after deleting the last cluster:\n%s", empty)
	}
}

// Run against an isolated database initialized with the packaged SQL.
func TestKubernetesClusterMonitoringMySQL(t *testing.T) {
	dsn := os.Getenv("MONITOR_KUBERNETES_LOG_TEST_DSN")
	if dsn == "" {
		t.Skip("MONITOR_KUBERNETES_LOG_TEST_DSN is not set")
	}
	database, err := xorm.NewEngine("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	previous := x
	x = database
	defer func() { x = previous }()

	var existing []*models.KubernetesClusterTable
	if err := x.SQL("select * from kubernetes_cluster order by id").Find(&existing); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syncKubernetesClusterEndpoints(existing); err != nil {
			t.Error(err)
		}
	}()
	clusters := append(existing, &models.KubernetesClusterTable{Id: 90000001, ClusterName: "cluster-monitor-first"},
		&models.KubernetesClusterTable{Id: 90000002, ClusterName: "cluster-monitor-second"})
	for i := 0; i < 2; i++ {
		if err := syncKubernetesClusterEndpoints(clusters); err != nil {
			t.Fatal(err)
		}
	}
	firstID := kubernetesClusterEndpointGUID(90000001)
	secondID := kubernetesClusterEndpointGUID(90000002)
	for _, search := range []string{".", "cluster-monitor-first", firstID} {
		err, options := SearchHostByType(search, "k8s")
		found := false
		for _, option := range options {
			if option.OptionValue == firstID && option.OptionText == firstID && option.OptionName == "cluster-monitor-first" {
				found = true
			}
		}
		if err != nil || !found {
			t.Fatalf("cluster search for %q: %v, %v", search, options, err)
		}
	}
	var membership int
	_, err = x.SQL("select count(*) from endpoint_group_rel where endpoint in (?,?) and endpoint_group=?", firstID, secondID, kubernetesClusterEndpointGroup).Get(&membership)
	if err != nil || membership != 2 {
		t.Fatalf("default group membership: %d, %v", membership, err)
	}
	if _, err = x.Exec("update endpoint_new set alarm_enable=0 where guid=?", firstID); err != nil {
		t.Fatal(err)
	}
	// An existing cluster can lose its default membership without changing its name.
	if _, err = x.Exec("delete from endpoint_group_rel where endpoint=? and endpoint_group=?", firstID, kubernetesClusterEndpointGroup); err != nil {
		t.Fatal(err)
	}
	const otherGroup = "custom-k8s-test"
	if _, err = x.Exec("insert into endpoint_group(guid,display_name,monitor_type) values (?,?,'k8s')", otherGroup, otherGroup); err != nil {
		t.Fatal(err)
	}
	defer x.Exec("delete from endpoint_group where guid=?", otherGroup)
	if err = AddGroupEndpointRel(firstID, otherGroup); err != nil {
		t.Fatal(err)
	}
	// A relation saved through the UI has a generated GUID, not the endpoint GUID.
	if _, err = x.Exec("update endpoint_group_rel set guid='manual-k8s-test' where endpoint=? and endpoint_group=?", secondID, kubernetesClusterEndpointGroup); err != nil {
		t.Fatal(err)
	}
	if err = syncKubernetesClusterEndpoints(clusters); err != nil {
		t.Fatal(err)
	}
	_, err = x.SQL("select count(*) from endpoint_group_rel where endpoint=? and endpoint_group=?", firstID, kubernetesClusterEndpointGroup).Get(&membership)
	if err != nil || membership != 1 {
		t.Fatalf("restored default group membership: %d, %v", membership, err)
	}
	// Repair each representation independently while preserving the UI membership.
	if _, err = x.Exec("delete from endpoint where guid=?", firstID); err != nil {
		t.Fatal(err)
	}
	if _, err = x.Exec("delete from endpoint_new where guid=?", secondID); err != nil {
		t.Fatal(err)
	}
	if err = syncKubernetesClusterEndpoints(clusters); err != nil {
		t.Fatal(err)
	}
	var legacyName string
	if _, err = x.SQL("select name from endpoint where guid=?", firstID).Get(&legacyName); err != nil || legacyName != clusters[len(existing)].ClusterName {
		t.Fatalf("restored legacy endpoint: %q, %v", legacyName, err)
	}
	var relations []models.EndpointGroupRelTable
	if err = x.SQL("select * from endpoint_group_rel where endpoint in (?,?)", firstID, secondID).Find(&relations); err != nil {
		t.Fatal(err)
	}
	var manual, custom bool
	for _, rel := range relations {
		if rel.Endpoint == secondID && rel.EndpointGroup == kubernetesClusterEndpointGroup && rel.Guid == "manual-k8s-test" {
			manual = true
		}
		if rel.Endpoint == firstID && rel.EndpointGroup == otherGroup {
			custom = true
		}
	}
	if !manual || !custom || len(relations) != 3 {
		t.Fatalf("unexpected memberships after repair: %+v", relations)
	}
	clusters[len(existing)].ClusterName += "-renamed"
	if err = syncKubernetesClusterEndpoints(clusters); err != nil {
		t.Fatal(err)
	}
	first, err := GetEndpointNew(&models.EndpointNewTable{Guid: firstID})
	if err != nil || first.Name != clusters[len(existing)].ClusterName || first.AlarmEnable != 0 {
		t.Fatalf("renamed endpoint: %+v, %v", first, err)
	}
	second, err := GetEndpointNew(&models.EndpointNewTable{Guid: secondID})
	if err != nil || second.MonitorType != "k8s" {
		t.Fatalf("second endpoint: %+v, %v", second, err)
	}
	strategies, _, err := getAlarmStrategyWithExprNew(kubernetesClusterEndpointGroup)
	if err != nil || len(strategies) != 19 {
		t.Fatalf("default strategies: %d, %v", len(strategies), err)
	}
	guid, address, ip, pod, cluster := buildRuleReplaceExprNew([]*models.EndpointNewTable{&first, &second})
	rules := buildRuleFileContentNew("k8s-test", guid, address, ip, pod, cluster, strategies)
	for _, rule := range rules.Rules {
		if !strings.Contains(rule.Expr, `e_guid=~"`+firstID+"|"+secondID+`"`) || strings.Contains(rule.Expr, "$guid") {
			t.Errorf("rule %s fails to scope both clusters: %s", rule.Alert, rule.Expr)
		}
	}
	if err = syncKubernetesClusterEndpoints(existing); err != nil {
		t.Fatal(err)
	}
	if _, err = GetEndpointNew(&models.EndpointNewTable{Guid: firstID}); err == nil {
		t.Fatal("cluster endpoint remained after unregistering")
	}
}
