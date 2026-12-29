package db

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/WeBankPartners/open-monitor/monitor-server/middleware/log"
	m "github.com/WeBankPartners/open-monitor/monitor-server/models"
	"go.uber.org/zap"
)

// endpoint_new.name can be truncated. The original endpoint and the managed
// or legacy relation together supply the full, cluster-scoped identity.
type podTarget struct {
	Guid        string
	Name        string
	Namespace   string
	ClusterID   int `xorm:"cluster_id"`
	ClusterName string
	UID         string `xorm:"pod_uid"`
}

func podTargets(guids []string) (map[string]podTarget, error) {
	result := make(map[string]podTarget)
	if len(guids) == 0 {
		return result, nil
	}
	placeholders, args := createListParams(guids, "")
	var rows []podTarget
	err := x.SQL(`select e.guid,e.name,coalesce(p.namespace,r.namespace) as namespace,
 c.id as cluster_id,c.cluster_name,p.pod_uid from endpoint e
 left join kubernetes_log_pod p on p.endpoint_guid=e.guid
 left join kubernetes_endpoint_rel r on p.endpoint_guid is null and r.endpoint_guid=e.guid
 join kubernetes_cluster c on c.id=coalesce(p.cluster_id,r.kubernete_id)
 where e.export_type='pod' and e.guid in (`+placeholders+")", args...).Find(&rows)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Name == "" || row.ClusterName == "" || row.Namespace == "" {
			continue
		}
		if old, ok := result[row.Guid]; ok && old != row {
			return nil, fmt.Errorf("ambiguous Kubernetes Pod %s", row.Guid)
		}
		result[row.Guid] = row
	}
	return result, nil
}

func getPodTarget(guid string) (podTarget, error) {
	rows, err := podTargets([]string{guid})
	if err != nil {
		return podTarget{}, err
	}
	target, ok := rows[guid]
	if !ok {
		return podTarget{}, fmt.Errorf("missing cluster, namespace or name for Pod %s", guid)
	}
	return target, nil
}

func (p podTarget) resourceExpr(expr string) string {
	return strings.NewReplacer(`"k8s-cadvisor-$k8s_cluster"`, strconv.Quote(k8sCadvisorJobPrefix+p.ClusterName),
		`"$pod"`, strconv.Quote(p.Name), `"$k8s_namespace"`, strconv.Quote(p.Namespace)).Replace(expr)
}

// IsScopedPodStrategy limits per-member rules to built-in metrics that
// explicitly request the cluster, namespace and Pod selectors.
func IsScopedPodStrategy(s *m.AlarmStrategyMetricObj) bool {
	return s.MetricType == "pod" && m.IsPodResourceMetric(s.MetricName) && s.Metric == s.MetricName+"__pod" &&
		strings.Contains(s.MetricExpr, `namespace="$k8s_namespace"`) && strings.Contains(s.MetricExpr, `pod="$pod"`) && strings.Contains(s.MetricExpr, `job="k8s-cadvisor-$k8s_cluster"`)
}

// A rule per member prevents cross-products of cluster, namespace and Pod
// names. Static labels survive Pod deletion in Alertmanager's resolved event.
func podRules(name string, s *m.AlarmStrategyMetricObj, p podTarget) []*m.RFRule {
	strategy := *s
	strategy.MetricExpr = p.resourceExpr(strategy.MetricExpr)
	rules := buildRuleFileContentNew(name, "", "", "", "", "", []*m.AlarmStrategyMetricObj{&strategy}).Rules
	for _, r := range rules {
		r.Labels["e_guid"] = p.Guid
		r.Labels["k8s_cluster"] = kubernetesClusterEndpointGUID(p.ClusterID)
		r.Labels["namespace"] = p.Namespace
		r.Labels["pod"] = p.Name
		if p.UID != "" {
			r.Labels["uid"] = p.UID
		}
		r.Annotations.Summary = strings.Replace(r.Annotations.Summary, "{{$labels.instance}}", "{{$labels.e_guid}}", 1)
		r.Annotations.Description += ` cluster={{$labels.k8s_cluster}} namespace={{$labels.namespace}} pod={{$labels.pod}}`
	}
	return rules
}

func buildScopedRules(name string, endpoints []*m.EndpointNewTable, strategies []*m.AlarmStrategyMetricObj, guid, address, ip, pod, clusters string) (m.RFGroup, error) {
	var normal, resources []*m.AlarmStrategyMetricObj
	for _, s := range strategies {
		if IsScopedPodStrategy(s) {
			resources = append(resources, s)
		} else {
			normal = append(normal, s)
		}
	}
	group := buildRuleFileContentNew(name, guid, address, ip, pod, clusters, normal)
	if len(resources) == 0 {
		return group, nil
	}
	var ids []string
	for _, e := range endpoints {
		if e.MonitorType == "pod" {
			ids = append(ids, e.Guid)
		}
	}
	targets, err := podTargets(ids)
	if err != nil {
		return group, err
	}
	for _, id := range ids {
		p, ok := targets[id]
		if !ok {
			log.Warn(nil, log.LOGGER_APP, "Skipping Pod rule without complete Kubernetes identity", zap.String("endpoint", id))
			continue
		}
		for _, s := range resources {
			group.Rules = append(group.Rules, podRules(name, s, p)...)
		}
	}
	return group, nil
}

// Add exact matchers to every KSM selector, including both sides of
// and/unless. Only called for the six built-in health metrics.
func podHealthExpr(template, cluster string, tags []*m.TagDto) (string, []*m.TagDto, error) {
	var filters []*m.TagDto
	if _, ok := kubernetesClusterEndpointID(cluster); !ok {
		return "", nil, fmt.Errorf("invalid Kubernetes cluster endpoint %q", cluster)
	}
	if !strings.Contains(template, `e_guid="$guid"`) {
		return "", nil, fmt.Errorf("missing Kubernetes cluster selector")
	}
	selector := "e_guid=" + strconv.Quote(cluster)
	for _, tag := range tags {
		if tag == nil || len(tag.TagValue) == 0 {
			continue
		}
		switch tag.TagName {
		case "namespace", "pod", "uid", "container":
		default:
			continue
		}
		if tag.TagName == "container" && !strings.Contains(template, "kube_pod_container_") {
			continue
		}
		filter := *tag
		op := "="
		if filter.Equal == "notin" {
			op = "!="
		} else {
			filter.Equal = "in"
		}
		filters = append(filters, &filter)
		value := tag.TagValue[0]
		if len(tag.TagValue) > 1 {
			values := make([]string, len(tag.TagValue))
			for i, v := range tag.TagValue {
				values[i] = regexp.QuoteMeta(v)
			}
			value = strings.Join(values, "|")
			if op == "=" {
				op = "=~"
			} else {
				op = "!~"
			}
		}
		selector += "," + tag.TagName + op + strconv.Quote(value)
	}
	return strings.ReplaceAll(template, `e_guid="$guid"`, selector), filters, nil
}

// PodChart builds the same scoped query for the object, saved and ad-hoc
// dashboards. nil means that this is not a built-in Pod chart.
func PodChart(metric, kind, guid string, tags []*m.TagDto) (*m.QueryMonitorData, error) {
	health := m.IsPodHealthMetric(metric)
	if !(health && (kind == "k8s" || kind == "pod") || kind == "pod" && m.IsPodResourceMetric(metric)) {
		return nil, nil
	}
	metricKind := "pod"
	if health {
		metricKind = "k8s"
	}
	expr, err := GetPromQLByMetric(metric, metricKind, "")
	if err != nil {
		return nil, err
	}
	if expr == "" {
		return nil, fmt.Errorf("Pod metric %s is not installed", metric)
	}
	if !health && !strings.Contains(expr, `namespace="$k8s_namespace"`) {
		return nil, nil
	}
	query := &m.QueryMonitorData{Metric: []string{metric}, Legend: "$custom", CustomDashboard: true, SameEndpoint: true}
	if kind == "pod" {
		p, err := getPodTarget(guid)
		if err != nil {
			return nil, err
		}
		query.PodCluster = p.ClusterName
		if health {
			guid = kubernetesClusterEndpointGUID(p.ClusterID)
			for _, kv := range [][2]string{{"namespace", p.Namespace}, {"pod", p.Name}, {"uid", p.UID}} {
				if kv[1] != "" {
					tags = append(tags, &m.TagDto{TagName: kv[0], Equal: "in", TagValue: []string{kv[1]}})
				}
			}
		} else {
			expr = p.resourceExpr(expr)
		}
	} else {
		cl, err := GetKubernetesClusterByEndpoint(guid)
		if err != nil {
			return nil, err
		}
		query.PodCluster = cl.ClusterName
	}
	query.Endpoint = []string{guid}
	if health {
		expr, query.TagValues, err = podHealthExpr(expr, guid, tags)
		if err != nil {
			return nil, err
		}
	}
	query.PromQ = expr
	return query, nil
}
