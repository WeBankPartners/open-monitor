package models

type KubernetesLogPluginRequest struct {
	RequestID string                     `json:"requestId"`
	Inputs    []KubernetesLogPluginInput `json:"inputs"`
}

type KubernetesLogPluginInput struct {
	CallbackParameter    string                       `json:"callbackParameter"`
	Guid                 string                       `json:"guid"`
	ConfigGuid           string                       `json:"configGuid"`
	ClusterGuid          string                       `json:"clusterGuid"`
	ClusterName          string                       `json:"clusterName"`
	Namespace            string                       `json:"namespace"`
	WorkloadID           string                       `json:"workloadId"`
	ConfigKey            string                       `json:"configKey"`
	ServiceGroupGuid     string                       `json:"serviceGroupGuid"`
	LogPathList          []string                     `json:"logPathList"`
	LogMonitorTemplate   string                       `json:"logMonitorTemplate"`
	LogMonitorPrefixCode string                       `json:"logMonitorPrefixCode"`
	LogMonitorName       string                       `json:"logMonitorName"`
	LogServiceCodeList   []PluginUpdateServiceCodeObj `json:"logServiceCodeList"`
}

type KubernetesLogPluginOutput struct {
	CallbackParameter string `json:"callbackParameter"`
	Guid              string `json:"guid"`
	ConfigGuid        string `json:"configGuid,omitempty"`
	Status            string `json:"status,omitempty"`
	MatchedPods       int    `json:"matchedPods"`
	ConfiguredPods    int    `json:"configuredPods"`
	ScrapedPods       int    `json:"scrapedPods"`
	ErrorCode         string `json:"errorCode"`
	ErrorMessage      string `json:"errorMessage"`
}
