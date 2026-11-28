package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/WeBankPartners/go-common-lib/pcre"
	"github.com/WeBankPartners/open-monitor/monitor-server/models"
)

const legacyLogMonitorFilter = " and not exists (select 1 from kubernetes_log_policy_path pp where pp.monitor_guid=log_metric_monitor.guid)"

var (
	kubernetesLogMu   sync.Mutex
	kubernetesLogWake = make(chan struct{}, 1)
	kubeNamespace     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	kubeLogPath       = regexp.MustCompile(`^(/[a-zA-Z0-9_.\*-]+)+$`)
	kubeMetricPrefix  = regexp.MustCompile(`^[a-zA-Z0-9_]{1,48}$`)
)

type kubernetesLogPolicy struct {
	Guid         string
	ClusterID    int `xorm:"cluster_id"`
	Namespace    string
	WorkloadID   string `xorm:"workload_id"`
	ConfigKey    string
	ServiceGroup string
	SpecHash     string
	Enabled      bool
	Revision     int
}

type kubernetesLogPolicyPath struct {
	PolicyGuid  string
	LogPath     string
	MonitorGuid string
	GroupGuid   string
}

func validateKubernetesLogPolicy(input *models.KubernetesLogPluginInput) error {
	if input.Namespace == "" {
		input.Namespace = "default"
	}
	if !kubeNamespace.MatchString(input.Namespace) {
		return fmt.Errorf("invalid namespace")
	}
	if len(strings.TrimSpace(input.WorkloadID)) == 0 || len(input.WorkloadID) > 128 ||
		len(strings.TrimSpace(input.ConfigKey)) == 0 || len(input.ConfigKey) > 64 {
		return fmt.Errorf("workloadId and configKey are required (up to 128 and 64 bytes)")
	}
	if input.ServiceGroupGuid == "" || input.LogMonitorTemplate == "" {
		return fmt.Errorf("serviceGroupGuid and logMonitorTemplate are required")
	}
	if !kubeMetricPrefix.MatchString(input.LogMonitorPrefixCode) || len(input.LogMonitorName) > 64 {
		return fmt.Errorf("invalid logMonitorPrefixCode or logMonitorName")
	}
	if len(input.LogPathList) == 0 {
		return fmt.Errorf("logPathList is required")
	}
	for i, value := range input.LogPathList {
		value = strings.TrimSpace(value)
		if len(value) > 255 || !kubeLogPath.MatchString(value) || path.Clean(value) != value ||
			path.Base(value) == "." || path.Base(value) == ".." {
			return fmt.Errorf("invalid container log path %q", value)
		}
		input.LogPathList[i] = value
	}
	sort.Strings(input.LogPathList)
	for i := 1; i < len(input.LogPathList); i++ {
		if input.LogPathList[i-1] == input.LogPathList[i] {
			return fmt.Errorf("duplicate log path %q", input.LogPathList[i])
		}
	}
	for _, code := range input.LogServiceCodeList {
		if code.SourceValue == "" || code.TargetValue == "" || len(code.SourceValue) > 255 ||
			len(code.TargetValue) > 64 || (code.Regulative != 0 && code.Regulative != 1) {
			return fmt.Errorf("invalid logServiceCodeList entry")
		}
		if code.Regulative == 1 {
			if _, compileErr := pcre.Compile(code.SourceValue, 0); compileErr != nil {
				return fmt.Errorf("invalid regular expression in logServiceCodeList: %s", compileErr.Message)
			}
		}
	}
	return nil
}

func kubernetesLogID(values ...string) string {
	data, _ := json.Marshal(values)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:16])
}

func kubernetesLogCluster(input models.KubernetesLogPluginInput) (models.KubernetesClusterTable, error) {
	var cluster models.KubernetesClusterTable
	var found bool
	var err error
	switch {
	case input.ClusterGuid != "":
		found, err = x.SQL("select * from kubernetes_cluster where guid=?", input.ClusterGuid).Get(&cluster)
	case input.ClusterName != "":
		found, err = x.SQL("select * from kubernetes_cluster where cluster_name=?", input.ClusterName).Get(&cluster)
	default:
		return cluster, fmt.Errorf("clusterGuid or clusterName is required")
	}
	if err == nil && (!found || (input.ClusterName != "" && input.ClusterName != cluster.ClusterName)) {
		err = fmt.Errorf("registered Kubernetes cluster not found")
	}
	return cluster, err
}

func WakeKubernetesLogSync() {
	select {
	case kubernetesLogWake <- struct{}{}:
	default:
	}
}

func UpsertKubernetesLogPolicy(input models.KubernetesLogPluginInput, operator string) (string, error) {
	if err := validateKubernetesLogPolicy(&input); err != nil {
		return "", err
	}
	kubernetesLogMu.Lock()
	defer kubernetesLogMu.Unlock()
	cluster, err := kubernetesLogCluster(input)
	if err != nil {
		return "", err
	}
	if _, err = getSimpleServiceGroup(input.ServiceGroupGuid); err != nil {
		return "", err
	}
	template, err := GetLogMonitorTemplate(input.LogMonitorTemplate)
	if err != nil {
		return "", err
	}
	if template == nil || len(template.MetricList) == 0 {
		return "", fmt.Errorf("log monitor template has no metrics")
	}
	if template.LogType != models.LogMonitorJsonType && template.LogType != models.LogMonitorRegularType {
		return "", fmt.Errorf("Kubernetes log policies require a JSON or regular-expression template")
	}
	if len(input.LogServiceCodeList) > 0 {
		hasCode := false
		for _, param := range template.ParamList {
			if param.Name == "code" {
				hasCode = true
				break
			}
		}
		if !hasCode {
			return "", fmt.Errorf("log monitor template has no code parameter")
		}
	}
	spec := []interface{}{input.ServiceGroupGuid, input.LogPathList, input.LogMonitorTemplate,
		input.LogMonitorPrefixCode, input.LogMonitorName, input.LogServiceCodeList, template.UpdateTime}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	specHash := kubernetesLogID(string(specJSON))
	policyID := kubernetesLogID(fmt.Sprint(cluster.Id), input.Namespace, input.WorkloadID, input.ConfigKey)
	var policy kubernetesLogPolicy
	exists, err := x.SQL("select * from kubernetes_log_policy where guid=?", policyID).Get(&policy)
	if err != nil {
		return "", err
	}
	if exists && policy.ServiceGroup != input.ServiceGroupGuid {
		return "", fmt.Errorf("existing config belongs to another service group")
	}
	if exists && policy.SpecHash == specHash {
		if !policy.Enabled {
			if _, err = x.Exec("update kubernetes_log_policy set enabled=1,revision=revision+1 where guid=?", policyID); err != nil {
				return "", err
			}
			WakeKubernetesLogSync()
		}
		return policyID, nil
	}
	var previous []kubernetesLogPolicyPath
	if err = x.SQL("select * from kubernetes_log_policy_path where policy_guid=?", policyID).Find(&previous); err != nil {
		return "", err
	}
	actions, err := kubernetesLogPolicyActions(policyID, input, operator, previous)
	if err != nil {
		return "", err
	}
	session := x.NewSession()
	defer session.Close()
	if err = session.Begin(); err != nil {
		return "", err
	}
	defer session.Rollback()
	if exists {
		result, updateErr := session.Exec("update kubernetes_log_policy set spec_hash=?,enabled=1,revision=revision+1 where guid=? and revision=?",
			specHash, policyID, policy.Revision)
		if updateErr != nil {
			return "", updateErr
		}
		count, countErr := result.RowsAffected()
		if countErr != nil || count != 1 {
			return "", fmt.Errorf("configuration changed concurrently, retry the request")
		}
	} else {
		_, err = session.Exec("insert into kubernetes_log_policy(guid,cluster_id,namespace,workload_id,config_key,service_group,spec_hash,enabled,revision) values (?,?,?,?,?,?,?,1,1)",
			policyID, cluster.Id, input.Namespace, input.WorkloadID, input.ConfigKey, input.ServiceGroupGuid, specHash)
		if err != nil {
			return "", err
		}
	}
	for _, action := range actions {
		if _, err = session.Exec(append([]interface{}{action.Sql}, action.Param...)...); err != nil {
			return "", err
		}
	}
	if err = session.Commit(); err != nil {
		return "", err
	}
	WakeKubernetesLogSync()
	return policyID, nil
}

func kubernetesLogPolicyActions(policyID string, input models.KubernetesLogPluginInput, operator string,
	previous []kubernetesLogPolicyPath) ([]*Action, error) {
	var actions []*Action
	desired := make(map[string]bool, len(input.LogPathList))
	oldPaths := make(map[string]kubernetesLogPolicyPath, len(previous))
	for _, logPath := range input.LogPathList {
		desired[logPath] = true
	}
	for _, row := range previous {
		oldPaths[row.LogPath] = row
		actions = append(actions,
			&Action{Sql: "delete from metric where log_metric_group=?", Param: []interface{}{row.GroupGuid}},
			&Action{Sql: "delete from log_metric_string_map where log_metric_group=?", Param: []interface{}{row.GroupGuid}},
			&Action{Sql: "delete from log_metric_group where guid=?", Param: []interface{}{row.GroupGuid}},
		)
		if !desired[row.LogPath] {
			actions = append(actions,
				&Action{Sql: "delete from log_metric_endpoint_rel where log_metric_monitor=?", Param: []interface{}{row.MonitorGuid}},
				&Action{Sql: "delete from log_metric_monitor where guid=?", Param: []interface{}{row.MonitorGuid}},
				&Action{Sql: "delete from kubernetes_log_policy_path where monitor_guid=?", Param: []interface{}{row.MonitorGuid}},
			)
		}
	}
	for _, logPath := range input.LogPathList {
		row, exists := oldPaths[logPath]
		if !exists {
			row = kubernetesLogPolicyPath{MonitorGuid: "lmm_" + kubernetesLogID(policyID, logPath), GroupGuid: "lmg_" + kubernetesLogID(policyID, logPath)}
			actions = append(actions,
				&Action{Sql: "insert into log_metric_monitor(guid,service_group,log_path,monitor_type,update_time) values (?,?,?,'pod',?)",
					Param: []interface{}{row.MonitorGuid, input.ServiceGroupGuid, logPath, time.Now()}},
				&Action{Sql: "insert into kubernetes_log_policy_path(policy_guid,log_path,monitor_guid,group_guid) values (?,?,?,?)",
					Param: []interface{}{policyID, logPath, row.MonitorGuid, row.GroupGuid}},
			)
		}
		prefix := input.LogMonitorPrefixCode
		if len(input.LogPathList) > 1 {
			prefix += "_" + kubernetesLogID(logPath)[:8]
		}
		group := models.LogMetricGroupWithTemplate{LogMetricGroupGuid: row.GroupGuid, LogMetricMonitorGuid: row.MonitorGuid,
			LogMonitorTemplateGuid: input.LogMonitorTemplate, ServiceGroup: input.ServiceGroupGuid, MonitorType: "pod",
			Name: input.LogMonitorName, MetricPrefixCode: prefix}
		for _, code := range input.LogServiceCodeList {
			group.CodeStringMap = append(group.CodeStringMap, &models.LogMetricStringMapTable{
				SourceValue: code.SourceValue, TargetValue: code.TargetValue, Regulative: code.Regulative})
		}
		groupActions, _, _, err := getCreateLogMetricGroupActions(&group, operator, nil, nil, nil, false)
		if err != nil {
			return nil, err
		}
		actions = append(actions, groupActions...)
	}
	return actions, nil
}

func DisableKubernetesLogPolicy(configID string) error {
	kubernetesLogMu.Lock()
	defer kubernetesLogMu.Unlock()
	var policy kubernetesLogPolicy
	found, err := x.SQL("select * from kubernetes_log_policy where guid=?", configID).Get(&policy)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("Kubernetes log configuration not found")
	}
	if policy.Enabled {
		if _, err = x.Exec("update kubernetes_log_policy set enabled=0,revision=revision+1 where guid=?", configID); err != nil {
			return err
		}
		WakeKubernetesLogSync()
	}
	return nil
}
