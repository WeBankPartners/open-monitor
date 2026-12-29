package db

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/models"
	"xorm.io/xorm"
)

func kubeLogTestPod(t *testing.T, uid, ip string) kubernetesPod {
	t.Helper()
	var pod kubernetesPod
	contents := fmt.Sprintf(`{
		"metadata":{"uid":%q,"name":"orders-0","namespace":"apps",
			"labels":{"wecube.io/log-monitor":"enabled"},"annotations":{"wecube.io/log-monitor-workload-id":"orders"}},
		"spec":{"containers":[{"name":"log-exporter","ports":[{"containerPort":9100,"protocol":"TCP"}]}]},
		"status":{"podIP":%q,"hostIP":"10.0.1.2","phase":"Running","containerStatuses":[{"name":"log-exporter","ready":true}]}
	}`, uid, ip)
	if err := json.Unmarshal([]byte(contents), &pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func TestKubernetesLogPodDiscovery(t *testing.T) {
	pod := kubeLogTestPod(t, "uid-1", "10.1.2.5")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/apps/pods" ||
			r.URL.Query().Get("labelSelector") != "wecube.io/log-monitor=enabled" ||
			r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected PodList request: %s", r.URL)
		}
		if r.URL.Query().Get("continue") == "" {
			fmt.Fprint(w, `{"metadata":{"continue":"second"},"items":[]}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": []kubernetesPod{pod}})
	}))
	defer server.Close()
	pods, err := listKubernetesPods(context.Background(), server.Client(), server.URL, "test-token", "apps", kubernetesLogLabel+"=enabled")
	if err != nil || len(pods) != 1 {
		t.Fatalf("list pods: %v, %d pods", err, len(pods))
	}
	if address, ready := kubernetesLogPodAddress(pods[0], "apps"); !ready || address != "10.1.2.5:9100" {
		t.Fatalf("unexpected pod address: %s, %v", address, ready)
	}
	pods[0].Spec.HostNetwork = true
	if _, ready := kubernetesLogPodAddress(pods[0], "apps"); ready {
		t.Fatal("host-network Pod must not be scraped as a sidecar")
	}
}

func TestKubernetesLogTargetRemoval(t *testing.T) {
	dir := t.TempDir()
	targets := []models.FileSdObj{{Targets: []string{"10.1.2.5:9100"}, Labels: models.FileSdLabel{EGuid: "pod"}}}
	if err := writeKubernetesLogTargetFile(dir, targets); err != nil {
		t.Fatal(err)
	}
	if err := writeKubernetesLogTargetFile(dir, []models.FileSdObj{}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, kubernetesLogTargetFile))
	if err != nil || string(content) != "[]" {
		t.Fatalf("empty targets: %s, %v", content, err)
	}
}

func TestKubernetesLogScrapeStatusUsesCurrentConfiguration(t *testing.T) {
	var response map[string]interface{}
	data := `{"data":{"result":[
		{"metric":{"e_guid":"old"},"value":[100.0,"88.25"]},
		{"metric":{"e_guid":"current"},"value":[100.0,"95.5"]},
		{"metric":{"e_guid":"current"},"value":[100.0,"97"]}
	]}}`
	if err := json.Unmarshal([]byte(data), &response); err != nil {
		t.Fatal(err)
	}
	if count := countKubernetesLogScrapes(response, map[string]float64{"old": 90, "current": 90}); count != 1 {
		t.Fatalf("expected only the current scrape to count, got %d", count)
	}
}

type kubeLogTestTransport func(*http.Request) (*http.Response, error)

func (transport kubeLogTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return transport(r)
}

// Run against an isolated MySQL database initialized with the packaged SQL.
func TestKubernetesLogLifecycleMySQL(t *testing.T) {
	dsn := os.Getenv("MONITOR_KUBERNETES_LOG_TEST_DSN")
	if dsn == "" {
		t.Skip("MONITOR_KUBERNETES_LOG_TEST_DSN is not set")
	}
	database, err := xorm.NewEngine("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	original := x
	x = database
	defer func() { x = original }()
	var mu sync.Mutex
	pods, listFailed, rejectRules := []kubernetesPod{}, false, false
	var sent []string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if listFailed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": pods})
	}))
	defer api.Close()
	exporter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var jobs []models.LogMetricMonitorNeObj
		if r.URL.Path != "/log_metric/config" || json.NewDecoder(r.Body).Decode(&jobs) != nil {
			t.Error("unexpected exporter config request")
		}
		body, _ := json.Marshal(jobs)
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, string(body))
		if rejectRules {
			fmt.Fprint(w, `{"status":"ERROR","message":"test rejection"}`)
			return
		}
		fmt.Fprint(w, `{"status":"OK"}`)
	}))
	defer exporter.Close()
	exporterURL, _ := url.Parse(exporter.URL)
	originalClient := kubernetesLogExporterClient
	kubernetesLogExporterClient = &http.Client{Transport: kubeLogTestTransport(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		copy.URL.Host = exporterURL.Host
		return http.DefaultTransport.RoundTrip(copy)
	})}
	defer func() { kubernetesLogExporterClient = originalClient }()

	suffix := kubernetesLogID(time.Now().String())[:12]
	cluster, group, template := "cluster-"+suffix, "group-"+suffix, "template-"+suffix
	exec := func(query string, args ...interface{}) {
		t.Helper()
		if _, execErr := x.Exec(append([]interface{}{query}, args...)...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	exec("insert into kubernetes_cluster(cluster_name,api_server,token,guid) values (?,?,?,?)", cluster, api.URL, "test-token", cluster)
	exec("insert into service_group(guid,display_name,service_type) values (?,?,?)", group, group, "subsystem")
	exec("insert into panel_recursive(guid,display_name,endpoint) values (?,?,?)", group, group, "")
	exec("insert into log_monitor_template(guid,name,log_type,json_regular,update_time) values (?,?,'json',?,now())", template, template, `(\{.*\})`)
	exec("insert into log_param_template(guid,log_monitor_template,name,json_key) values (?,?,?,?)", suffix, template, "code", "code")
	exec("insert into log_metric_template(guid,log_monitor_template,log_param_name,metric,agg_type) values (?,?,?,?,'count')",
		suffix, template, "code", "count")
	exec("insert into log_metric_monitor(guid,service_group,log_path,monitor_type) values (?,?,?,'host')", suffix, group, "/logs/vm.log")
	input := models.KubernetesLogPluginInput{ClusterGuid: cluster, Namespace: "apps", WorkloadID: "orders", ConfigKey: "trade",
		ServiceGroupGuid: group, LogMonitorTemplate: template, LogMonitorPrefixCode: "orders",
		LogPathList: []string{"/logs/orders.log"}, LogServiceCodeList: []models.PluginUpdateServiceCodeObj{{SourceValue: "A", TargetValue: "TRADE"}}}
	upsert := func() string {
		t.Helper()
		configID, saveErr := UpsertKubernetesLogPolicy(input, "test")
		if saveErr != nil {
			t.Fatal(saveErr)
		}
		return configID
	}
	configID := upsert()
	if upsert() != configID {
		t.Fatal("repeated registration changed the config ID")
	}
	other := input
	other.WorkloadID = "other-app"
	other.LogPathList = []string{"/logs/other-app.log"}
	other.LogMonitorPrefixCode = "other"
	if _, err := UpsertKubernetesLogPolicy(other, "test"); err != nil {
		t.Fatal(err)
	}
	clusterRow, err := kubernetesLogCluster(input)
	if err != nil {
		t.Fatal(err)
	}
	scope := kubernetesLogScope{ClusterID: clusterRow.Id, Namespace: "apps"}
	syncPods := func() {
		t.Helper()
		if err := syncKubernetesLogScope(scope); err != nil {
			t.Fatal(err)
		}
	}
	status, err := KubernetesLogPolicyStatus(configID)
	if err != nil || status.Status != "pending" {
		t.Fatalf("status before discovery: %+v, %v", status, err)
	}
	mu.Lock()
	pods = []kubernetesPod{kubeLogTestPod(t, "old-uid", "10.1.2.5")}
	rejectRules = true
	mu.Unlock()
	if err := syncKubernetesLogScope(scope); err == nil {
		t.Fatal("rejected exporter update should be retried")
	}
	mu.Lock()
	rejectRules = false
	mu.Unlock()
	syncPods()
	syncPods()
	mu.Lock()
	if len(sent) != 2 || !strings.Contains(sent[1], "TRADE") || strings.Contains(sent[1], "vm.log") || strings.Contains(sent[1], "other-app.log") {
		t.Errorf("unexpected initial payloads: %v", sent)
	}
	mu.Unlock()

	discovered := kubernetesLogPodPrefix + kubernetesLogID(fmt.Sprint(clusterRow.Id), "old-uid") + kubernetesLogPodSuffix
	manualPod := "legacy_" + suffix + "_pod"
	exec("insert into kubernetes_endpoint_rel(kubernete_id,endpoint_guid,pod_guid,namespace) values (?,?,?,?)",
		clusterRow.Id, manualPod, "legacy-uid", "legacy-apps")
	for _, test := range []struct {
		guid      string
		namespace string
		managed   bool
	}{
		{discovered, "apps", true},
		{manualPod, "legacy-apps", false},
	} {
		info, err := GetKubernetesEndpointInfo(test.guid)
		if err != nil || info.ClusterName != cluster || info.Namespace != test.namespace || info.Managed != test.managed {
			t.Fatalf("Pod details for %s: %+v, %v", test.guid, info, err)
		}
	}
	for _, search := range []string{"orders-0", "10.1.2.5", discovered} {
		err, options := SearchHostByType(search, "pod")
		if err != nil || len(options) != 1 || options[0].OptionValue != discovered || options[0].OptionText != discovered || options[0].OptionName != "orders-0 (10.1.2.5)" {
			t.Fatalf("Pod search for %s: %v, %v", search, options, err)
		}
	}

	for _, search := range []string{"orders-0", discovered} {
		query := models.AlarmEndpointQuery{Search: search, Page: 1, Size: 10, BasicType: []string{"pod"}}
		if err := ListAlarmEndpoints(&query); err != nil || query.ResultNum != 1 || len(query.Result) != 1 ||
			query.Result[0].Guid != discovered || query.Result[0].DisplayName != "orders-0" {
			t.Fatalf("Pod object list for %s: %+v, %v", search, query, err)
		}
	}
	for _, agentOnly := range []bool{false, true} {
		options, err := ListServiceGroupEndpoint(group, "pod", agentOnly)
		if err != nil || len(options) != 1 || options[0].Guid != discovered || options[0].DisplayName != "orders-0" {
			t.Fatalf("Pod log options (agentOnly=%v): %v, %v", agentOnly, options, err)
		}
	}

	assertAssociation := func(groupID string, managed bool) {
		t.Helper()
		options, err := GetOrgEndpoint(groupID)
		if err != nil || len(options) != 1 || options[0].OptionValue != discovered || options[0].Managed != managed {
			t.Fatalf("organization endpoints for %s: %v, %v", groupID, options, err)
		}
		var links []models.EndpointServiceRelTable
		if err := x.SQL("select * from endpoint_service_rel where endpoint=? and service_group=?", discovered, groupID).Find(&links); err != nil || len(links) != 1 {
			t.Fatalf("effective relation for %s: %v, %v", groupID, links, err)
		}
	}
	assertAssociation(group, true)
	for i := 0; i < 2; i++ {
		if err := syncKubernetesPodDefaultGroup(); err != nil {
			t.Fatal(err)
		}
	}
	assertPodGroup := func(endpoint string, expected int) {
		t.Helper()
		var current, legacy int
		_, err := x.SQL("select count(*) from endpoint_group_rel where endpoint=? and endpoint_group=?", endpoint, kubernetesPodGroup).Get(&current)
		if err != nil || current != expected {
			t.Fatalf("Pod default group membership for %s: %d, %v", endpoint, current, err)
		}
		_, err = x.SQL(`select count(*) from grp_endpoint r join endpoint e on e.id=r.endpoint_id
			join grp g on g.id=r.grp_id where e.guid=? and g.name=?`, endpoint, kubernetesPodGroup).Get(&legacy)
		if err != nil || legacy != expected {
			t.Fatalf("Pod legacy default group membership for %s: %d, %v", endpoint, legacy, err)
		}
	}
	assertPodGroup(discovered, 1)
	mu.Lock()
	pods[0].Status.ContainerStatuses[0].Ready = false
	mu.Unlock()
	syncPods()
	assertPodGroup(discovered, 1)
	assertAssociation(group, true)
	mu.Lock()
	pods[0].Status.ContainerStatuses[0].Ready = true
	mu.Unlock()
	syncPods()
	if err := UpdateOrgEndpoint(models.UpdateOrgPanelEndpointParam{Guid: group}, "test"); err != nil {
		t.Fatal(err)
	}
	assertAssociation(group, true)

	manualGroup := "manual-" + suffix
	exec("insert into service_group(guid,display_name,service_type) values (?,?,?)", manualGroup, manualGroup, "subsystem")
	exec("insert into panel_recursive(guid,display_name,endpoint) values (?,?,?)", manualGroup, manualGroup, discovered)
	if err := Transaction(getUpdateServiceEndpointAction(manualGroup, time.Now().Format(models.DatetimeFormat), "test", []string{discovered})); err != nil {
		t.Fatal(err)
	}
	assertAssociation(manualGroup, false)

	// Older organization saves could erase the policy-owned relation while leaving the rules applied.
	exec("delete from endpoint_service_rel where endpoint=? and service_group=?", discovered, group)
	syncPods()
	assertAssociation(group, true)
	assertAssociation(manualGroup, false)

	input.LogServiceCodeList[0].TargetValue = "TRADE_UPDATED"
	if upsert() != configID {
		t.Fatal("code update should reuse the config ID")
	}
	syncPods()
	mu.Lock()
	if !strings.Contains(sent[len(sent)-1], "TRADE_UPDATED") {
		t.Errorf("same-path update did not reach exporter: %v", sent)
	}
	listFailed = true
	mu.Unlock()
	if err := syncKubernetesLogScope(scope); err == nil {
		t.Fatal("list failure should surface")
	}
	assertPods := func(wantUID string) {
		t.Helper()
		var rows []kubernetesLogPod
		if err := x.SQL("select * from kubernetes_log_pod where cluster_id=?", scope.ClusterID).Find(&rows); err != nil {
			t.Fatal(err)
		}
		if wantUID == "" && len(rows) == 0 {
			return
		}
		if len(rows) != 1 || rows[0].PodUID != wantUID || rows[0].AppliedHash == "" {
			t.Fatalf("unexpected endpoints: %+v", rows)
		}
	}
	assertPods("old-uid")
	mu.Lock()
	pods = []kubernetesPod{kubeLogTestPod(t, "new-uid", "10.1.2.6")}
	listFailed = false
	mu.Unlock()
	syncPods()
	assertPods("new-uid")
	assertPodGroup(discovered, 0)
	var obsolete models.EndpointNewTable
	if found, err := x.Where("guid=?", discovered).Get(&obsolete); err != nil || found {
		t.Fatalf("Pod that disappeared after a complete list is still registered: %v, %v", found, err)
	}
	if options, err := GetOrgEndpoint(manualGroup); err != nil || len(options) != 0 {
		t.Fatalf("replaced Pod still appears in the manual organization: %v, %v", options, err)
	}
	if err := DisableKubernetesLogPolicy(configID); err != nil {
		t.Fatal(err)
	}
	syncPods()
	assertPods("")
	mu.Lock()
	if sent[len(sent)-1] != "[]" {
		t.Fatalf("disabling should clear the sidecar: %s", sent[len(sent)-1])
	}
	mu.Unlock()

	// WeCube workloads must exist in the inventory before log monitoring is configured.
	app := kubeLogTestPod(t, "inventory-uid", "10.1.2.7")
	app.Metadata.Labels["wecube-pod-auto-tag"] = "inventory"
	app.Metadata.Labels["correlation_id"] = "inventory"
	delete(app.Metadata.Labels, kubernetesLogLabel)
	delete(app.Metadata.Annotations, kubernetesLogWorkload)
	sidecar := app.Spec.Containers
	app.Spec.Containers = nil
	business := map[string]kubernetesPodBusiness{
		"inventory": {WorkloadName: "inventory", Namespace: "apps", Groups: []string{group}},
	}
	system := kubeLogTestPod(t, "system-uid", "10.1.2.8")
	system.Metadata.Labels = nil
	system.Metadata.Annotations = nil
	discovered = kubernetesLogPodPrefix + kubernetesLogID(fmt.Sprint(clusterRow.Id), "inventory-uid") + kubernetesLogPodSuffix
	mu.Lock()
	pods = []kubernetesPod{app, system}
	mu.Unlock()
	if err := reconcileKubernetesPods(); err != nil {
		t.Fatal(err)
	}
	assertPodGroup(discovered, 1)
	var rawEndpoint models.EndpointNewTable
	if found, err := x.Where("guid=?", discovered).Get(&rawEndpoint); err != nil || !found {
		t.Fatalf("cluster-wide discovery with no matching policy: %+v, %v", rawEndpoint, err)
	}
	if err := reconcileKubernetesPodList(clusterRow, "apps", pods, business); err != nil {
		t.Fatal(err)
	}
	assertAssociation(group, true)
	var inventory []kubernetesLogPod
	if err := x.SQL("select * from kubernetes_log_pod where cluster_id=?", scope.ClusterID).Find(&inventory); err != nil ||
		len(inventory) != 1 || inventory[0].EndpointGuid != discovered || inventory[0].Ready || inventory[0].AppliedHash != "" {
		t.Fatalf("inventory with no sidecar: %+v, %v", inventory, err)
	}
	if err := Transaction(getUpdateServiceEndpointAction(group, time.Now().Format(models.DatetimeFormat), "test", nil)); err != nil {
		t.Fatal(err)
	}
	assertAssociation(group, true)

	app.Metadata.Labels[kubernetesLogLabel] = "enabled"
	app.Metadata.Annotations[kubernetesLogWorkload] = "inventory"
	app.Spec.Containers = sidecar
	if err := CreateLogMetricMonitor(&models.LogMetricMonitorCreateDto{
		ServiceGroup: group, MonitorType: "pod", LogPath: []string{"/logs/manual.log"},
		EndpointRel: []*models.LogMetricEndpointRelTable{{SourceEndpoint: discovered, TargetEndpoint: discovered}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileKubernetesPodList(clusterRow, "apps", []kubernetesPod{app, system}, business); err != nil {
		t.Fatal(err)
	}
	assertPods("inventory-uid")
	mu.Lock()
	payload := sent[len(sent)-1]
	mu.Unlock()
	if !strings.Contains(payload, "/logs/manual.log") {
		t.Fatalf("UI-created log path did not reach the exporter: %s", payload)
	}

	// Deleting the log rule removes the exporter configuration while retaining
	// the Pod and its automatically managed business association.
	exec("delete from log_metric_endpoint_rel where source_endpoint=?", discovered)
	if err := reconcileKubernetesPodList(clusterRow, "apps", []kubernetesPod{app, system}, business); err != nil {
		t.Fatal(err)
	}
	assertAssociation(group, true)
	mu.Lock()
	payload = sent[len(sent)-1]
	mu.Unlock()
	if payload != "[]" {
		t.Fatalf("expected empty exporter rules, got %s", payload)
	}

	previous := discovered
	app.Metadata.UID = "inventory-replacement"
	discovered = kubernetesLogPodPrefix + kubernetesLogID(fmt.Sprint(clusterRow.Id), app.Metadata.UID) + kubernetesLogPodSuffix
	if err := reconcileKubernetesPodList(clusterRow, "apps", []kubernetesPod{app}, business); err != nil {
		t.Fatal(err)
	}
	assertAssociation(group, true)
	if found, err := x.Where("guid=?", previous).Get(&models.EndpointNewTable{}); err != nil || found {
		t.Fatalf("obsolete inventory endpoint still exists: %v, %v", found, err)
	}
}
