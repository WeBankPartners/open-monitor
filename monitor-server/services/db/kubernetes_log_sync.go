package db

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/middleware/log"
	"github.com/WeBankPartners/open-monitor/monitor-server/models"
	"github.com/WeBankPartners/open-monitor/monitor-server/services/datasource"
	"go.uber.org/zap"
)

const (
	kubernetesLogLabel      = "wecube.io/log-monitor"
	kubernetesLogWorkload   = "wecube.io/log-monitor-workload-id"
	kubernetesLogJob        = "k8s-log-sidecar"
	kubernetesLogTargetFile = "kubernetes_log.json"
	kubernetesLogPodPrefix  = "k8slog_"
	kubernetesLogPodSuffix  = "_pod"
	kubernetesPodGroup      = "default_pod_group"
)

// IsKubernetesLogEndpointGUID also recognizes IDs from Pods that have already been removed.
func IsKubernetesLogEndpointGUID(guid string) bool {
	if !strings.HasPrefix(guid, kubernetesLogPodPrefix) || !strings.HasSuffix(guid, kubernetesLogPodSuffix) ||
		len(guid) != len(kubernetesLogPodPrefix)+32+len(kubernetesLogPodSuffix) {
		return false
	}
	_, err := hex.DecodeString(guid[len(kubernetesLogPodPrefix) : len(guid)-len(kubernetesLogPodSuffix)])
	return err == nil
}

type kubernetesLogScope struct {
	ClusterID int `xorm:"cluster_id"`
	Namespace string
}

type kubernetesLogPod struct {
	EndpointGuid string
	PodUID       string `xorm:"pod_uid"`
	WorkloadID   string `xorm:"workload_id"`
	Address      string
	Ready        bool
	AppliedHash  string
}

type kubernetesPod struct {
	Metadata struct {
		UID               string            `json:"uid"`
		Name              string            `json:"name"`
		Namespace         string            `json:"namespace"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
		DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		HostNetwork bool `json:"hostNetwork"`
		Containers  []struct {
			Name  string `json:"name"`
			Ports []struct {
				ContainerPort int    `json:"containerPort"`
				Protocol      string `json:"protocol"`
			} `json:"ports"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		PodIP             string `json:"podIP"`
		HostIP            string `json:"hostIP"`
		Phase             string `json:"phase"`
		ContainerStatuses []struct {
			Name  string `json:"name"`
			Ready bool   `json:"ready"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

type kubernetesLogBinding struct {
	MonitorGuid  string
	ServiceGroup string
	Revision     int
}

func kubernetesLogErrors(failures []error) error {
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("%d reconciliation error(s), first: %w", len(failures), failures[0])
}

var kubernetesPodAPIClient = &http.Client{
	Timeout: 12 * time.Second,
	// Use the same TLS settings as the registered cluster connection.
	Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var kubernetesLogExporterClient = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func listKubernetesPods(ctx context.Context, client *http.Client, apiServer, token, namespace, selector string) ([]kubernetesPod, error) {
	if !strings.Contains(apiServer, "://") {
		apiServer = "https://" + apiServer
	}
	endpoint, err := url.Parse(apiServer)
	if err != nil || endpoint.Host == "" || endpoint.Scheme != "https" || endpoint.User != nil {
		return nil, fmt.Errorf("invalid registered Kubernetes API address")
	}
	endpoint.Path = "/api/v1/pods"
	if namespace != "" {
		endpoint.Path = "/api/v1/namespaces/" + namespace + "/pods"
	}
	params := url.Values{"limit": {"250"}}
	if selector != "" {
		params.Set("labelSelector", selector)
	}
	var result []kubernetesPod
	seenPages := map[string]bool{}
	for {
		endpoint.RawQuery = params.Encode()
		request, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if reqErr != nil {
			return nil, reqErr
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, reqErr := client.Do(request)
		if reqErr != nil {
			return nil, reqErr
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, fmt.Errorf("Kubernetes list pods returned HTTP %d for namespace %s", response.StatusCode, namespace)
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []kubernetesPod `json:"items"`
		}
		err = json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(&page)
		response.Body.Close()
		if err != nil || page.Items == nil {
			return nil, fmt.Errorf("invalid Kubernetes PodList for namespace %s", namespace)
		}
		result = append(result, page.Items...)
		if page.Metadata.Continue == "" {
			return result, nil
		}
		if seenPages[page.Metadata.Continue] {
			return nil, fmt.Errorf("Kubernetes repeated a PodList continuation token")
		}
		seenPages[page.Metadata.Continue] = true
		params.Set("continue", page.Metadata.Continue)
	}
}

func kubernetesLogPodAddress(pod kubernetesPod, namespace string) (string, bool) {
	if pod.Metadata.Namespace != namespace || pod.Metadata.UID == "" || pod.Metadata.Name == "" ||
		pod.Metadata.Labels[kubernetesLogLabel] != "enabled" || pod.Metadata.Annotations[kubernetesLogWorkload] == "" ||
		pod.Metadata.DeletionTimestamp != nil || pod.Spec.HostNetwork || pod.Status.Phase != "Running" {
		return "", false
	}
	ip := net.ParseIP(pod.Status.PodIP)
	if ip == nil || !ip.IsGlobalUnicast() || ip.Equal(net.ParseIP(pod.Status.HostIP)) {
		return "", false
	}
	for _, container := range pod.Spec.Containers {
		if container.Name != "log-exporter" {
			continue
		}
		for _, port := range container.Ports {
			if port.ContainerPort == 9100 && (port.Protocol == "" || port.Protocol == "TCP") {
				for _, status := range pod.Status.ContainerStatuses {
					if status.Name == "log-exporter" && status.Ready {
						return net.JoinHostPort(ip.String(), "9100"), true
					}
				}
			}
		}
	}
	return "", false
}

func StartKubernetesLogSync() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		if err := reconcileKubernetesLogs(); err != nil {
			log.Warn(nil, log.LOGGER_APP, "Kubernetes log monitoring sync failed", zap.Error(err))
		}
		select {
		case <-ticker.C:
		case <-kubernetesLogWake:
		}
	}
}

func reconcileKubernetesLogs() error {
	podErr := reconcileKubernetesPods()
	targetErr := writeKubernetesLogTargets()
	if podErr != nil {
		return podErr
	}
	return targetErr
}

func reconcileKubernetesPods() error {
	var clusters []models.KubernetesClusterTable
	if err := x.Table("kubernetes_cluster").Find(&clusters); err != nil {
		return err
	}
	var scopes []kubernetesLogScope
	if err := x.SQL(`select cluster_id,namespace from kubernetes_log_policy where enabled=1
		union select cluster_id,namespace from kubernetes_log_pod`).Find(&scopes); err != nil {
		return err
	}
	scopesByCluster := make(map[int][]kubernetesLogScope, len(clusters))
	for _, scope := range scopes {
		scopesByCluster[scope.ClusterID] = append(scopesByCluster[scope.ClusterID], scope)
	}
	var failures []error
	for _, cluster := range clusters {
		clusterScopes := scopesByCluster[cluster.Id]
		delete(scopesByCluster, cluster.Id)
		pods, err := fetchKubernetesPods(cluster, "")
		if err != nil {
			failures = append(failures, fmt.Errorf("cluster %s Pod discovery: %w", cluster.ClusterName, err))
			// Some existing policies use a namespace-scoped token.
			for _, scope := range clusterScopes {
				if err = syncKubernetesLogScope(scope); err != nil {
					failures = append(failures, fmt.Errorf("cluster %s namespace %s: %w", cluster.ClusterName, scope.Namespace, err))
				}
			}
			continue
		}
		business, err := kubernetesPodBusinessGroups(pods)
		if err != nil {
			failures = append(failures, fmt.Errorf("cluster %s business association: %w", cluster.ClusterName, err))
		}
		byNamespace := make(map[string][]kubernetesPod)
		for _, scope := range clusterScopes {
			byNamespace[scope.Namespace] = nil
		}
		for _, pod := range pods {
			if wecubePodWorkload(pod) != "" || pod.Metadata.Labels[kubernetesLogLabel] == "enabled" {
				byNamespace[pod.Metadata.Namespace] = append(byNamespace[pod.Metadata.Namespace], pod)
			}
		}
		for namespace, namespacePods := range byNamespace {
			if err = reconcileKubernetesPodList(cluster, namespace, namespacePods, business); err != nil {
				failures = append(failures, fmt.Errorf("cluster %s namespace %s: %w", cluster.ClusterName, namespace, err))
			}
		}
	}
	for _, clusterScopes := range scopesByCluster {
		for _, scope := range clusterScopes {
			if err := removeKubernetesLogScope(scope); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if err := syncKubernetesPodDefaultGroup(); err != nil {
		failures = append(failures, fmt.Errorf("sync %s: %w", kubernetesPodGroup, err))
	}
	return kubernetesLogErrors(failures)
}

func syncKubernetesPodDefaultGroup() error {
	// The inventory includes existing Pods, so upgrades backfill group membership.
	// Mark membership changes for the existing Prometheus rule synchronization.
	missing := `select p.endpoint_guid from kubernetes_log_pod p
		where not exists (select 1 from endpoint_group_rel r where r.endpoint=p.endpoint_guid and r.endpoint_group=?)`
	return Transaction([]*Action{
		{Sql: `update endpoint_group set update_time=? where guid=? and monitor_type='pod'
			and exists (` + missing + ")",
			Param: []interface{}{time.Now().Format(models.DatetimeFormat), kubernetesPodGroup, kubernetesPodGroup}},
		{Sql: `insert into endpoint_group_rel(guid,endpoint,endpoint_group)
			select concat('k8spod_',md5(p.endpoint_guid)),p.endpoint_guid,g.guid
			from (` + missing + `) p join endpoint_group g on g.guid=? and g.monitor_type='pod'
			on duplicate key update guid=endpoint_group_rel.guid`,
			Param: []interface{}{kubernetesPodGroup, kubernetesPodGroup}},
		{Sql: `insert into grp_endpoint(grp_id,endpoint_id)
			select g.id,e.id from kubernetes_log_pod p join endpoint e on e.guid=p.endpoint_guid
			join grp g on g.name=? and g.endpoint_type='pod'
			where not exists (select 1 from grp_endpoint r where r.grp_id=g.id and r.endpoint_id=e.id)
			on duplicate key update endpoint_id=grp_endpoint.endpoint_id`, Param: []interface{}{kubernetesPodGroup}},
	})
}

func fetchKubernetesPods(cluster models.KubernetesClusterTable, namespace string) ([]kubernetesPod, error) {
	token, err := decryptKubernetesToken(&cluster)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pods, err := listKubernetesPods(ctx, kubernetesPodAPIClient, cluster.ApiServer, token, namespace, "wecube-pod-auto-tag")
	if err != nil {
		return nil, err
	}
	// Also discover Pods from older log policies that have only the sidecar label.
	sidecars, err := listKubernetesPods(ctx, kubernetesPodAPIClient, cluster.ApiServer, token, namespace, kubernetesLogLabel+"=enabled")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(pods))
	for _, pod := range pods {
		seen[pod.Metadata.UID] = true
	}
	for _, pod := range sidecars {
		if !seen[pod.Metadata.UID] {
			pods = append(pods, pod)
			seen[pod.Metadata.UID] = true
		}
	}
	return pods, nil
}

func syncKubernetesLogScope(scope kubernetesLogScope) error {
	var cluster models.KubernetesClusterTable
	found, err := x.SQL("select * from kubernetes_cluster where id=?", scope.ClusterID).Get(&cluster)
	if err != nil {
		return err
	}
	if !found {
		return removeKubernetesLogScope(scope)
	}
	pods, err := fetchKubernetesPods(cluster, scope.Namespace)
	if err != nil {
		return err
	}
	business, businessErr := kubernetesPodBusinessGroups(pods)
	if err = reconcileKubernetesPodList(cluster, scope.Namespace, pods, business); err != nil {
		return err
	}
	return businessErr
}

func reconcileKubernetesPodList(cluster models.KubernetesClusterTable, namespace string, pods []kubernetesPod,
	business map[string]kubernetesPodBusiness) error {
	// Only a complete list can remove endpoints.
	var existing []kubernetesLogPod
	if err := x.SQL("select * from kubernetes_log_pod where cluster_id=? and namespace=?", cluster.Id, namespace).Find(&existing); err != nil {
		return err
	}
	old := make(map[string]kubernetesLogPod, len(existing))
	for _, row := range existing {
		old[row.PodUID] = row
	}
	var failures []error
	for _, pod := range pods {
		if pod.Metadata.Namespace != namespace || pod.Metadata.UID == "" || pod.Metadata.Name == "" {
			continue
		}
		row, known := old[pod.Metadata.UID]
		if pod.Metadata.DeletionTimestamp != nil || pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" {
			continue
		}
		delete(old, pod.Metadata.UID)
		pluginWorkload := wecubePodWorkload(pod)
		address, ready := kubernetesLogPodAddress(pod, namespace)
		if (pluginWorkload == "" && !ready) || net.ParseIP(pod.Status.PodIP) == nil {
			if known && row.Ready {
				if _, err := x.Exec("update kubernetes_log_pod set ready=0 where endpoint_guid=?", row.EndpointGuid); err != nil {
					failures = append(failures, err)
				}
			}
			continue
		}
		link := business[pluginWorkload]
		var groups []string
		if link.Namespace == namespace && strings.EqualFold(link.WorkloadName, pod.Metadata.Labels["wecube-pod-auto-tag"]) {
			groups = link.Groups
		}
		kubernetesLogMu.Lock()
		err := reconcileKubernetesLogPod(cluster, pod, row, pluginWorkload, address, groups, business != nil)
		kubernetesLogMu.Unlock()
		if err != nil {
			failures = append(failures, fmt.Errorf("pod %s: %w", pod.Metadata.Name, err))
		}
	}
	for _, row := range old {
		if err := deleteKubernetesLogPod(row.EndpointGuid); err != nil {
			failures = append(failures, err)
		}
	}
	return kubernetesLogErrors(failures)
}

func removeKubernetesLogScope(scope kubernetesLogScope) error {
	var endpoints []string
	if err := x.SQL("select endpoint_guid from kubernetes_log_pod where cluster_id=? and namespace=?",
		scope.ClusterID, scope.Namespace).Find(&endpoints); err != nil {
		return err
	}
	for _, endpoint := range endpoints {
		if err := deleteKubernetesLogPod(endpoint); err != nil {
			return err
		}
	}
	return nil
}

func reconcileKubernetesLogPod(cluster models.KubernetesClusterTable, pod kubernetesPod, old kubernetesLogPod,
	pluginWorkload, address string, groups []string, updateBusiness bool) error {
	endpointID := kubernetesLogPodPrefix + kubernetesLogID(fmt.Sprint(cluster.Id), pod.Metadata.UID) + kubernetesLogPodSuffix
	workloadID := pluginWorkload
	var bindings []kubernetesLogBinding
	logWorkload := pod.Metadata.Annotations[kubernetesLogWorkload]
	if pod.Metadata.Labels[kubernetesLogLabel] == "enabled" && logWorkload != "" && len(logWorkload) <= 128 {
		workloadID = logWorkload
		if err := x.SQL(`select pp.monitor_guid,p.service_group,p.revision from kubernetes_log_policy p
			join kubernetes_log_policy_path pp on pp.policy_guid=p.guid
			join service_group sg on sg.guid=p.service_group
			where p.cluster_id=? and p.namespace=? and p.workload_id=? and p.enabled=1 order by pp.monitor_guid`,
			cluster.Id, pod.Metadata.Namespace, logWorkload).Find(&bindings); err != nil {
			return err
		}
	}
	if len(bindings) == 0 && pluginWorkload == "" {
		if old.EndpointGuid == "" {
			return nil
		}
		if err := sendLogMetricConfig(kubernetesLogExporterClient, address, []byte("[]")); err != nil {
			return err
		}
		return deleteKubernetesLogPod(endpointID)
	}
	if len(bindings) == 0 && old.EndpointGuid == "" {
		var legacy models.EndpointNewTable
		found, err := x.SQL(`select e.guid from endpoint_new e join kubernetes_endpoint_rel r on r.endpoint_guid=e.guid
			where r.kubernete_id=? and r.namespace=? and e.monitor_type='pod' and e.name=? limit 1`,
			cluster.Id, pod.Metadata.Namespace, pod.Metadata.Name).Get(&legacy)
		if err != nil || found {
			return err
		}
	}
	current, err := currentKubernetesLogBindings(endpointID)
	if err != nil {
		return err
	}
	ready := address != ""
	changed := !sameKubernetesLogBindings(current, bindings) || old.Address != address ||
		old.Ready != ready || old.WorkloadID != workloadID || old.EndpointGuid == ""
	if changed {
		if err = saveKubernetesLogPod(cluster, pod, endpointID, workloadID, address, bindings); err != nil {
			return err
		}
	}
	if updateBusiness {
		if err = syncKubernetesPodBusiness(endpointID, groups); err != nil {
			return err
		}
	}
	if !ready {
		return nil
	}
	var manual []kubernetesLogBinding
	if err = x.SQL(`select distinct m.guid as monitor_guid,m.service_group from log_metric_endpoint_rel r
		join log_metric_monitor m on m.guid=r.log_metric_monitor
		where r.source_endpoint=? and r.target_endpoint=? and m.monitor_type='pod'
		and not exists (select 1 from kubernetes_log_policy_path pp where pp.monitor_guid=m.guid)
		order by m.guid`, endpointID, endpointID).Find(&manual); err != nil {
		return err
	}
	bindings = append(bindings, manual...)
	if len(bindings) == 0 && old.AppliedHash == "" && len(current) == 0 {
		return nil
	}
	jobs, err := kubernetesLogJobs(bindings, endpointID)
	if err != nil {
		_, _ = x.Exec("update kubernetes_log_pod set applied_hash='' where endpoint_guid=?", endpointID)
		return err
	}
	payload, err := json.Marshal(jobs)
	if err != nil {
		return err
	}
	version, _ := json.Marshal(bindings)
	hash := kubernetesLogID(address, string(payload), string(version))
	if old.AppliedHash == hash && !changed {
		return nil
	}
	if _, err = x.Exec("update kubernetes_log_pod set ready=0 where endpoint_guid=?", endpointID); err != nil {
		return err
	}
	if err = sendLogMetricConfig(kubernetesLogExporterClient, address, payload); err != nil {
		return err
	}
	_, err = x.Exec("update kubernetes_log_pod set ready=1,applied_hash=?,configured_at=now(6) where endpoint_guid=?", hash, endpointID)
	return err
}

func currentKubernetesLogBindings(endpointID string) ([]kubernetesLogBinding, error) {
	var bindings []kubernetesLogBinding
	err := x.SQL(`select pp.monitor_guid,p.service_group,p.revision from log_metric_endpoint_rel r
		join kubernetes_log_policy_path pp on pp.monitor_guid=r.log_metric_monitor
		join kubernetes_log_policy p on p.guid=pp.policy_guid
		where r.source_endpoint=? and exists (select 1 from endpoint_service_rel es
			where es.endpoint=r.source_endpoint and es.service_group=p.service_group)
		order by pp.monitor_guid`,
		endpointID).Find(&bindings)
	return bindings, err
}

func sameKubernetesLogBindings(a, b []kubernetesLogBinding) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func saveKubernetesLogPod(cluster models.KubernetesClusterTable, pod kubernetesPod, endpointID, workloadID,
	address string, bindings []kubernetesLogBinding) error {
	endpointIP := pod.Status.PodIP
	// The endpoint_new IP column historically has room for 32 characters.
	if len(endpointIP) > 32 {
		endpointIP = ""
	}
	name := pod.Metadata.Name
	if len(name) > 96 {
		name = name[:96]
	}
	extend, _ := json.Marshal(models.EndpointExtendParamObj{NodeIp: pod.Status.HostIP})
	// Keep associations set manually or derived from WeCMDB across policy changes.
	actions := []*Action{
		{Sql: `insert into kubernetes_log_pod(endpoint_guid,cluster_id,namespace,pod_uid,workload_id,address,ready,applied_hash)
			values (?,?,?,?,?,?,?,'') on duplicate key update address=values(address),workload_id=values(workload_id),ready=values(ready)`,
			Param: []interface{}{endpointID, cluster.Id, pod.Metadata.Namespace, pod.Metadata.UID, workloadID, address, address != ""}},
		{Sql: `insert into endpoint(guid,name,ip,export_type,step,os_type,endpoint_version,address,address_agent)
			values (?,?,?,'pod',10,?,?,?,?) on duplicate key update ip=values(ip),os_type=values(os_type),address=values(address),address_agent=values(address_agent)`,
			Param: []interface{}{endpointID, pod.Metadata.Name, endpointIP, cluster.ClusterName, pod.Metadata.Namespace, address, address}},
		{Sql: `insert into endpoint_new(guid,name,ip,monitor_type,agent_address,endpoint_address,step,cluster,extend_param,create_user,update_user,update_time)
			values (?,?,?,'pod',?,?,10,'default',?,'system','system',?) on duplicate key update
			ip=values(ip),agent_address=values(agent_address),endpoint_address=values(endpoint_address),extend_param=values(extend_param),update_time=values(update_time)`,
			Param: []interface{}{endpointID, name, endpointIP, address, address, string(extend), time.Now().Format(models.DatetimeFormat)}},
		{Sql: `delete from endpoint_service_rel where endpoint=? and left(guid,?)<>? and not exists (select 1 from panel_recursive panel
			where panel.guid=endpoint_service_rel.service_group and
			locate(concat('^',endpoint_service_rel.endpoint,'^'),concat('^',panel.endpoint,'^'))>0)`,
			Param: []interface{}{endpointID, len(kubernetesBusinessRelationPrefix), kubernetesBusinessRelationPrefix}},
		{Sql: `delete from log_metric_endpoint_rel where source_endpoint=? and
			exists (select 1 from kubernetes_log_policy_path pp where pp.monitor_guid=log_metric_endpoint_rel.log_metric_monitor)`, Param: []interface{}{endpointID}},
	}
	seenGroups := map[string]bool{}
	for _, binding := range bindings {
		actions = append(actions, &Action{Sql: "insert into log_metric_endpoint_rel(guid,log_metric_monitor,source_endpoint,target_endpoint) values (?,?,?,?)",
			Param: []interface{}{kubernetesLogID(endpointID, binding.MonitorGuid), binding.MonitorGuid, endpointID, endpointID}})
		if !seenGroups[binding.ServiceGroup] {
			actions = append(actions, &Action{Sql: `insert into endpoint_service_rel(guid,endpoint,service_group)
				select ?,?,? where not exists (select 1 from endpoint_service_rel where endpoint=? and service_group=?)`,
				Param: []interface{}{kubernetesLogID(endpointID, binding.ServiceGroup), endpointID, binding.ServiceGroup, endpointID, binding.ServiceGroup}})
			seenGroups[binding.ServiceGroup] = true
		}
	}
	return Transaction(actions)
}

func deleteKubernetesLogPod(endpointID string) error {
	return Transaction([]*Action{
		{Sql: "delete from log_metric_endpoint_rel where source_endpoint=?", Param: []interface{}{endpointID}},
		{Sql: "delete from endpoint_service_rel where endpoint=?", Param: []interface{}{endpointID}},
		{Sql: `update endpoint_group set update_time=? where guid in
			(select endpoint_group from endpoint_group_rel where endpoint=?)`,
			Param: []interface{}{time.Now().Format(models.DatetimeFormat), endpointID}},
		{Sql: "delete from endpoint_group_rel where endpoint=?", Param: []interface{}{endpointID}},
		{Sql: "delete from grp_endpoint where endpoint_id in (select id from endpoint where guid=?)", Param: []interface{}{endpointID}},
		{Sql: "delete from endpoint_new where guid=?", Param: []interface{}{endpointID}},
		{Sql: "delete from endpoint where guid=?", Param: []interface{}{endpointID}},
		{Sql: "delete from kubernetes_log_pod where endpoint_guid=?", Param: []interface{}{endpointID}},
	})
}

func kubernetesLogJobs(bindings []kubernetesLogBinding, endpointID string) ([]*models.LogMetricMonitorNeObj, error) {
	allowed := make(map[string]bool, len(bindings))
	groups := map[string]bool{}
	for _, binding := range bindings {
		allowed[binding.MonitorGuid] = true
		groups[binding.ServiceGroup] = true
	}
	var configs []*models.LogMetricQueryObj
	for serviceGroup := range groups {
		config, err := getLogMetricByServiceGroup(serviceGroup, "", allowed, false)
		if err != nil {
			return nil, err
		}
		configs = append(configs, &config)
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].Guid < configs[j].Guid })
	allJobs := transLogMetricConfigToJobNew(configs, endpointID)
	if len(allJobs) != len(bindings) {
		return nil, fmt.Errorf("one or more bound Kubernetes log paths are unavailable")
	}
	sort.SliceStable(allJobs, func(i, j int) bool {
		if allJobs[i].ServiceGroup == allJobs[j].ServiceGroup {
			return allJobs[i].Path < allJobs[j].Path
		}
		return allJobs[i].ServiceGroup < allJobs[j].ServiceGroup
	})
	jobs := make([]*models.LogMetricMonitorNeObj, 0, len(allJobs))
	for _, job := range allJobs {
		job.TargetEndpoint = endpointID
		if len(jobs) > 0 {
			last := jobs[len(jobs)-1]
			if last.ServiceGroup == job.ServiceGroup && last.Path == job.Path {
				last.MetricGroupConfig = append(last.MetricGroupConfig, job.MetricGroupConfig...)
				last.JsonConfig = append(last.JsonConfig, job.JsonConfig...)
				last.MetricConfig = append(last.MetricConfig, job.MetricConfig...)
				continue
			}
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

func kubernetesLogScrapeConfig(dir string) string {
	return fmt.Sprintf("  - job_name: '%s'\n    file_sd_configs:\n      - files: [%q]\n\n",
		kubernetesLogJob, filepath.Join(dir, kubernetesLogTargetFile))
}

func writeKubernetesLogTargets() error {
	var pods []kubernetesLogPod
	if err := x.SQL(`select distinct kp.endpoint_guid,kp.address from kubernetes_log_pod kp
		join log_metric_endpoint_rel r on r.source_endpoint=kp.endpoint_guid
		join log_metric_monitor lm on lm.guid=r.log_metric_monitor
		left join kubernetes_log_policy_path pp on pp.monitor_guid=r.log_metric_monitor
		left join kubernetes_log_policy p on p.guid=pp.policy_guid
		where kp.ready=1 and kp.applied_hash<>'' and r.target_endpoint=kp.endpoint_guid
			and lm.monitor_type='pod' and (pp.monitor_guid is null or p.enabled=1) order by kp.endpoint_guid`).Find(&pods); err != nil {
		return err
	}
	targets := make([]models.FileSdObj, 0, len(pods))
	for _, pod := range pods {
		targets = append(targets, models.FileSdObj{Targets: []string{pod.Address}, Labels: models.FileSdLabel{EGuid: pod.EndpointGuid}})
	}
	return writeKubernetesLogTargetFile(models.Config().Prometheus.SdConfigPath, targets)
}

func writeKubernetesLogTargetFile(dir string, targets []models.FileSdObj) error {
	return writePrometheusTargetFile(dir, kubernetesLogTargetFile, targets)
}

func writePrometheusTargetFile(dir, name string, targets []models.FileSdObj) error {
	content, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	filename := filepath.Join(dir, name)
	if previous, readErr := os.ReadFile(filename); readErr == nil && bytes.Equal(previous, content) {
		return nil
	}
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(0644); err != nil {
		file.Close()
		return err
	}
	if _, err = file.Write(content); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filename)
}

func KubernetesLogPolicyStatus(configID string) (models.KubernetesLogPluginOutput, error) {
	output := models.KubernetesLogPluginOutput{ConfigGuid: configID, Status: "pending"}
	var policy kubernetesLogPolicy
	found, err := x.SQL("select * from kubernetes_log_policy where guid=?", configID).Get(&policy)
	if err != nil {
		return output, err
	}
	if !found {
		return output, fmt.Errorf("Kubernetes log configuration not found")
	}
	if !policy.Enabled {
		output.Status = "disabled"
		return output, nil
	}
	var endpoints []struct {
		EndpointGuid string
		ConfiguredAt float64
	}
	err = x.SQL(`select distinct kp.endpoint_guid,unix_timestamp(kp.configured_at) as configured_at from kubernetes_log_pod kp
		join log_metric_endpoint_rel r on r.source_endpoint=kp.endpoint_guid
		join kubernetes_log_policy_path pp on pp.monitor_guid=r.log_metric_monitor
		join kubernetes_log_policy p on p.guid=pp.policy_guid
		where p.guid=? and kp.ready=1 and kp.applied_hash<>'' and kp.configured_at>=p.updated_at`, configID).Find(&endpoints)
	if err != nil {
		return output, err
	}
	var matched struct{ Count int }
	_, err = x.SQL("select count(*) as count from kubernetes_log_pod where cluster_id=? and namespace=? and workload_id=?",
		policy.ClusterID, policy.Namespace, policy.WorkloadID).Get(&matched)
	if err != nil {
		return output, err
	}
	output.MatchedPods, output.ConfiguredPods = matched.Count, len(endpoints)
	if len(endpoints) == 0 {
		return output, nil
	}
	configured := make(map[string]float64, len(endpoints))
	for _, pod := range endpoints {
		configured[pod.EndpointGuid] = pod.ConfiguredAt
	}
	response, err := datasource.QueryPrometheusInstantRaw(`timestamp(up{job="`+kubernetesLogJob+`"} == 1)`, "")
	if err == nil {
		output.ScrapedPods = countKubernetesLogScrapes(response, configured)
	}
	if output.ConfiguredPods == output.MatchedPods {
		output.Status = "configured"
		if output.ScrapedPods == output.MatchedPods {
			output.Status = "scraped"
		}
	}
	return output, nil
}

func countKubernetesLogScrapes(response map[string]interface{}, endpoints map[string]float64) int {
	data, _ := response["data"].(map[string]interface{})
	rows, _ := data["result"].([]interface{})
	count := 0
	for _, row := range rows {
		sample, _ := row.(map[string]interface{})
		labels, _ := sample["metric"].(map[string]interface{})
		endpoint, _ := labels["e_guid"].(string)
		configured, exists := endpoints[endpoint]
		value, _ := sample["value"].([]interface{})
		if !exists || len(value) != 2 {
			continue
		}
		timestamp, _ := value[1].(string)
		scrapedAt, err := strconv.ParseFloat(timestamp, 64)
		if err == nil && scrapedAt >= configured {
			count++
			delete(endpoints, endpoint)
		}
	}
	return count
}
