package db

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/models"
)

const (
	kubernetesStateMetricsJob        = "k8s-state-metrics"
	kubernetesStateMetricsTargetFile = "kubernetes_state_metrics.json"
	kubernetesClusterEndpointPrefix  = "k8s_cluster_"
	kubernetesClusterEndpointGroup   = "default_k8s_group"
)

func kubernetesClusterEndpointGUID(clusterID int) string {
	return kubernetesClusterEndpointPrefix + strconv.Itoa(clusterID)
}

func kubernetesClusterEndpointID(guid string) (int, bool) {
	id, err := strconv.Atoi(strings.TrimPrefix(guid, kubernetesClusterEndpointPrefix))
	return id, err == nil && id > 0 && kubernetesClusterEndpointGUID(id) == guid
}

func GetKubernetesClusterByEndpoint(guid string) (cluster models.KubernetesClusterTable, err error) {
	id, ok := kubernetesClusterEndpointID(guid)
	if !ok {
		return cluster, fmt.Errorf("invalid Kubernetes cluster endpoint")
	}
	found, err := x.SQL("select id,cluster_name,api_server,kube_state_metrics_url from kubernetes_cluster where id=?", id).Get(&cluster)
	if err == nil && !found {
		err = fmt.Errorf("Kubernetes cluster %d is not registered", id)
	}
	return cluster, err
}

func parseKubeStateMetricsURL(value string) (models.FileSdObj, error) {
	target := models.FileSdObj{}
	if len(value) > 1024 {
		return target, fmt.Errorf("kube-state-metrics URL must be at most 1024 bytes")
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(value, "#") || strings.HasSuffix(parsed.Host, ":") {
		return target, fmt.Errorf("kube-state-metrics URL must be an HTTP(S) address without credentials, query or fragment")
	}
	port := parsed.Port()
	if port == "" {
		port = "80"
		if parsed.Scheme == "https" {
			port = "443"
		}
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return target, fmt.Errorf("kube-state-metrics URL has an invalid port")
	}
	host := parsed.Hostname()
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return target, fmt.Errorf("kube-state-metrics URL has an invalid IPv6 address")
	}
	path := parsed.Path
	if path == "" {
		path = "/metrics"
	}
	target.Targets = []string{net.JoinHostPort(host, strconv.Itoa(number))}
	target.Labels.Scheme = parsed.Scheme
	target.Labels.MetricsPath = path
	return target, nil
}

func normalizeKubeStateMetricsURL(value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed != "" {
		if _, err := parseKubeStateMetricsURL(trimmed); err != nil {
			return nil, err
		}
	}
	return &trimmed, nil
}

func writeKubernetesStateMetricsTargets(dir string, clusters []*models.KubernetesClusterTable) error {
	targets := make([]models.FileSdObj, 0, len(clusters))
	for _, cluster := range clusters {
		if cluster.KubeStateMetricsURL == "" {
			continue
		}
		target, err := parseKubeStateMetricsURL(cluster.KubeStateMetricsURL)
		if err != nil {
			return fmt.Errorf("cluster %s: %w", cluster.ClusterName, err)
		}
		target.Labels.EGuid = kubernetesClusterEndpointGUID(cluster.Id)
		targets = append(targets, target)
	}
	return writePrometheusTargetFile(dir, kubernetesStateMetricsTargetFile, targets)
}

func kubernetesStateMetricsScrapeConfig(dir string) string {
	return fmt.Sprintf("  - job_name: '%s'\n    scrape_interval: 30s\n    file_sd_configs:\n      - files: [%q]\n\n",
		kubernetesStateMetricsJob, filepath.Join(dir, kubernetesStateMetricsTargetFile))
}

func syncKubernetesClusterEndpoints(clusters []*models.KubernetesClusterTable) error {
	type clusterEndpoint struct {
		Guid       string
		Name       string
		LegacyName string
	}
	var current []clusterEndpoint
	// Cast the cluster GUID so MySQL can use the legacy utf8 endpoint.guid index.
	if err := x.SQL(`select n.guid,n.name,e.name as legacy_name from endpoint_new n
		left join endpoint e on e.guid=convert(n.guid using utf8) where n.monitor_type='k8s'`).Find(&current); err != nil {
		return err
	}
	registered := make(map[string]clusterEndpoint, len(current))
	for _, endpoint := range current {
		registered[endpoint.Guid] = endpoint
	}
	now := time.Now().Format(models.DatetimeFormat)
	var actions []*Action
	// The UI generates relation GUIDs independently of the cluster endpoint GUID.
	members := make(map[string]bool)
	if len(clusters) > 0 {
		var group []struct {
			MonitorType string
			Endpoint    string
		}
		if err := x.SQL(`select g.monitor_type,r.endpoint from endpoint_group g
			left join endpoint_group_rel r on r.endpoint_group=g.guid where g.guid=?`, kubernetesClusterEndpointGroup).Find(&group); err != nil {
			return err
		}
		if len(group) == 0 {
			actions = append(actions, &Action{Sql: `insert into endpoint_group(guid,display_name,monitor_type,create_user,update_user,update_time)
				values (?,?,'k8s','system','system',?) on duplicate key update guid=guid`,
				Param: []interface{}{kubernetesClusterEndpointGroup, kubernetesClusterEndpointGroup, now}})
		} else if group[0].MonitorType != "k8s" {
			return fmt.Errorf("endpoint group %s has unexpected type %q", kubernetesClusterEndpointGroup, group[0].MonitorType)
		}
		for _, rel := range group {
			members[rel.Endpoint] = true
		}
	}
	refreshRules := false
	for _, cluster := range clusters {
		endpoint := kubernetesClusterEndpointGUID(cluster.Id)
		old, exists := registered[endpoint]
		delete(registered, endpoint)
		if !exists || old.LegacyName != cluster.ClusterName {
			actions = append(actions, &Action{Sql: `insert into endpoint(guid,name,export_type,step,cluster,create_at) values (?,?,'k8s',30,'default',?)
				on duplicate key update name=values(name)`, Param: []interface{}{endpoint, cluster.ClusterName, now}})
		}
		if !exists || old.Name != cluster.ClusterName {
			actions = append(actions, &Action{Sql: `insert into endpoint_new(guid,name,monitor_type,step,cluster,create_user,update_user,update_time)
				values (?,?,'k8s',30,'default','system','system',?) on duplicate key update name=values(name),update_time=values(update_time)`,
				Param: []interface{}{endpoint, cluster.ClusterName, now}})
		}
		if !members[endpoint] {
			actions = append(actions, &Action{Sql: `insert into endpoint_group_rel(guid,endpoint,endpoint_group)
				select ?,?,g.guid from endpoint_group g left join endpoint_group_rel r on r.endpoint_group=g.guid and r.endpoint=?
				where g.guid=? and g.monitor_type='k8s' and r.guid is null
				on duplicate key update guid=endpoint_group_rel.guid`, Param: []interface{}{endpoint, endpoint, endpoint, kubernetesClusterEndpointGroup}})
		}
		if !exists || !members[endpoint] {
			refreshRules = true
		}
	}
	if refreshRules {
		actions = append(actions, &Action{Sql: "update endpoint_group set update_time=? where guid=?", Param: []interface{}{now, kubernetesClusterEndpointGroup}})
	}
	if len(actions) > 0 {
		if err := Transaction(actions); err != nil {
			return err
		}
	}
	for endpoint := range registered {
		if _, ok := kubernetesClusterEndpointID(endpoint); !ok {
			continue
		}
		closeActions, err := CloseAlarm(models.AlarmCloseParam{Endpoint: []string{endpoint}})
		if err != nil {
			return err
		}
		if err := deleteEndpoint(endpoint, "system", closeActions); err != nil {
			return err
		}
	}
	if refreshRules {
		return SyncPrometheusRuleFile(kubernetesClusterEndpointGroup, false)
	}
	return nil
}
