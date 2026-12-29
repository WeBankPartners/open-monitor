package db

import (
	"strings"

	"github.com/WeBankPartners/open-monitor/monitor-server/middleware/log"
	m "github.com/WeBankPartners/open-monitor/monitor-server/models"
	"go.uber.org/zap"
)

func alarmPodContext(a *m.AlarmProblemQuery) *m.PodContext {
	if a.IsCustom || strings.HasPrefix(a.EndpointTags, "ac_") {
		return nil
	}
	guid := a.EndpointGuid
	if guid == "" {
		guid = a.Endpoint
	}
	c := &m.PodContext{}
	switch {
	case m.IsPodHealthMetric(a.SMetric):
		if _, ok := kubernetesClusterEndpointID(guid); !ok {
			return nil
		}
		c.ClusterGuid = guid
	case m.IsPodResourceMetric(a.SMetric):
		if !strings.HasSuffix(guid, "_pod") && !strings.HasPrefix(guid, "eg__") && !strings.HasPrefix(guid, "sg__") {
			return nil
		}
	default:
		return nil
	}
	for _, pair := range strings.Split(a.Tags, "^") {
		key, val, _ := strings.Cut(pair, ":")
		switch key {
		case "pod":
			c.Pod = val
		case "namespace":
			c.Namespace = val
		case "uid":
			c.UID = val
		case "container":
			c.Container = val
		case "k8s_cluster":
			if c.ClusterGuid == "" {
				c.ClusterGuid = val
			}
		}
	}
	return c
}

// Apply label filters before computing totals and before pagination. Resolve
// current names and endpoints only for rows returned to the caller.
func filterPodAlarms(rows []*m.AlarmProblemQuery, filter *m.PodContext) []*m.AlarmProblemQuery {
	if filter == nil {
		return rows
	}
	out := rows[:0]
	for _, a := range rows {
		if c := alarmPodContext(a); c != nil && matchesPodFilter(c, filter) {
			a.PodContext = c
			out = append(out, a)
		}
	}
	return out
}

// Enrich from stored labels even after the Pod has gone. Never link a
// historical event to a replacement Pod by name alone.
func enrichPodAlarms(rows []*m.AlarmProblemQuery) {
	var uids, guids []string
	seen := map[string]bool{}
	hasCluster := false
	for _, a := range rows {
		if a.PodContext == nil {
			a.PodContext = alarmPodContext(a)
		}
		c := a.PodContext
		if c == nil || c.ClusterGuid == "" {
			continue
		}
		hasCluster = true
		if c.UID != "" {
			if !seen[c.UID] {
				uids = append(uids, c.UID)
				seen[c.UID] = true
			}
		} else if m.IsPodResourceMetric(a.SMetric) && c.Pod != "" && strings.HasSuffix(a.Endpoint, "_pod") && !seen[a.Endpoint] {
			guids = append(guids, a.Endpoint)
			seen[a.Endpoint] = true
		}
	}
	if !hasCluster {
		return
	}
	var clusters []m.KubernetesClusterTable
	if err := x.SQL("select id,cluster_name from kubernetes_cluster").Find(&clusters); err != nil {
		log.Warn(nil, log.LOGGER_APP, "Cannot resolve alarm cluster names", zap.Error(err))
	}
	names := map[string]string{}
	for _, cl := range clusters {
		names[kubernetesClusterEndpointGUID(cl.Id)] = cl.ClusterName
	}
	type key struct{ cluster, namespace, name, uid string }
	current := map[key]string{}
	if len(uids) > 0 {
		sql, args := createListParams(uids, "")
		var targets []podTarget
		if err := x.SQL(`select p.cluster_id,p.namespace,p.pod_uid,e.name,e.guid from kubernetes_log_pod p
    join endpoint e on e.guid=p.endpoint_guid where p.pod_uid in (`+sql+")", args...).Find(&targets); err != nil {
			log.Warn(nil, log.LOGGER_APP, "Cannot resolve alarm Pod UIDs", zap.Error(err))
		}
		for _, t := range targets {
			current[key{kubernetesClusterEndpointGUID(t.ClusterID), t.Namespace, t.Name, t.UID}] = t.Guid
		}
	}
	targets, err := podTargets(guids)
	if err != nil {
		log.Warn(nil, log.LOGGER_APP, "Cannot resolve Pod endpoints", zap.Error(err))
	}
	for _, a := range rows {
		c := a.PodContext
		if c == nil {
			continue
		}
		c.ClusterName = names[c.ClusterGuid]
		if c.UID != "" {
			c.PodEndpointGuid = current[key{c.ClusterGuid, c.Namespace, c.Pod, c.UID}]
		} else if t, ok := targets[a.Endpoint]; ok && c.Pod == t.Name && c.Namespace == t.Namespace && c.ClusterGuid == kubernetesClusterEndpointGUID(t.ClusterID) {
			c.PodEndpointGuid = t.Guid
		}
	}
}

func matchesPodFilter(c, f *m.PodContext) bool {
	return (f.ClusterGuid == "" || c.ClusterGuid == f.ClusterGuid) && (f.Namespace == "" || c.Namespace == f.Namespace) &&
		(f.Pod == "" || c.Pod == f.Pod) && (f.UID == "" || c.UID == f.UID) && (f.Container == "" || c.Container == f.Container)
}
