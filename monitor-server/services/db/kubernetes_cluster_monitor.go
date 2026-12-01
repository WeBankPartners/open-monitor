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
	var current []models.EndpointNewTable
	if err := x.SQL("select guid,name from endpoint_new where monitor_type='k8s'").Find(&current); err != nil {
		return err
	}
	registered := make(map[string]string, len(current))
	for _, endpoint := range current {
		registered[endpoint.Guid] = endpoint.Name
	}
	now := time.Now().Format(models.DatetimeFormat)
	var actions []*Action
	newMembers := false
	for _, cluster := range clusters {
		endpoint := kubernetesClusterEndpointGUID(cluster.Id)
		oldName, exists := registered[endpoint]
		delete(registered, endpoint)
		if exists && oldName == cluster.ClusterName {
			continue
		}
		actions = append(actions,
			&Action{Sql: `insert into endpoint(guid,name,export_type,step,cluster,create_at) values (?,?,'k8s',30,'default',?)
				on duplicate key update name=values(name)`, Param: []interface{}{endpoint, cluster.ClusterName, now}},
			&Action{Sql: `insert into endpoint_new(guid,name,monitor_type,step,cluster,create_user,update_user,update_time)
				values (?,?,'k8s',30,'default','system','system',?) on duplicate key update name=values(name),update_time=values(update_time)`,
				Param: []interface{}{endpoint, cluster.ClusterName, now}},
		)
		if !exists {
			newMembers = true
			actions = append(actions, &Action{Sql: `insert into endpoint_group_rel(guid,endpoint,endpoint_group)
				select ?,?,guid from endpoint_group where guid=? and monitor_type='k8s'
				on duplicate key update guid=endpoint_group_rel.guid`, Param: []interface{}{endpoint, endpoint, kubernetesClusterEndpointGroup}})
		}
	}
	if newMembers {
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
	if newMembers {
		return SyncPrometheusRuleFile(kubernetesClusterEndpointGroup, false)
	}
	return nil
}
