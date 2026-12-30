package models

// PodContext identifies the affected resource independently of the strategy's
// endpoint. A failed Pod can exist in kube-state-metrics without an agent.
type PodContext struct {
	ClusterGuid     string `json:"cluster_guid,omitempty"`
	ClusterName     string `json:"cluster_name,omitempty"`
	Namespace       string `json:"namespace,omitempty"`
	Pod             string `json:"pod"`
	UID             string `json:"uid,omitempty"`
	Container       string `json:"container,omitempty"`
	PodEndpointGuid string `json:"pod_endpoint_guid,omitempty"`
}

func IsPodHealthMetric(metric string) bool {
	switch metric {
	case "k8s_pod_not_ready", "k8s_pod_pending", "k8s_pod_failed",
		"k8s_pod_crash_loop", "k8s_pod_image_pull_error", "k8s_pod_container_restarts_15m":
		return true
	}
	return false
}

func IsPodResourceMetric(metric string) bool {
	return metric == "pod_cpu_used_percent" || metric == "pod_mem_used_percent" || metric == "pod_mem_working_set_mib"
}
