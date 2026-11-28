package db

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/models"
)

const kubernetesBusinessRelationPrefix = "k8s_business_"

// The workload and origin markers are written by the Kubernetes plugin even
// when log collection is disabled.
func wecubePodWorkload(pod kubernetesPod) string {
	if pod.Metadata.Labels["wecube-pod-auto-tag"] == "" {
		return ""
	}
	id := pod.Metadata.Labels["correlation_id"]
	if pod.Metadata.Annotations["wecube.io/created-by"] == "api" && pod.Metadata.Annotations["wecube.io/app-instance"] != "" {
		id = pod.Metadata.Annotations["wecube.io/app-instance"]
	}
	if len(id) > 128 {
		return ""
	}
	return id
}

type kubernetesWorkloadCI struct {
	Guid      string `json:"guid"`
	Name      string `json:"key_name"`
	Unit      string `json:"unit"`
	Subsystem string `json:"subsys"`
	Namespace string `json:"k8s_namespace"`
}

var kubernetesCMDBClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func queryKubernetesCMDB(ctx context.Context, base, token, ci string, ids []string) (map[string]kubernetesWorkloadCI, error) {
	rows := make(map[string]kubernetesWorkloadCI, len(ids))
	for start := 0; start < len(ids); start += 100 {
		end := start + 100
		if end > len(ids) {
			end = len(ids)
		}
		body, err := json.Marshal(map[string]interface{}{
			"criteria": map[string]interface{}{"attrName": "guid", "op": "in", "condition": ids[start:end]},
		})
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimRight(base, "/")+"/wecmdb/entities/"+ci+"/query", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", token)
		request.Header.Set("Content-Type", "application/json")
		response, err := kubernetesCMDBClient.Do(request)
		if err != nil {
			return nil, err
		}
		var result struct {
			Status string
			Data   []kubernetesWorkloadCI
		}
		err = json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&result)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || result.Status != "OK" {
			return nil, fmt.Errorf("WeCMDB %s query failed (HTTP %d)", ci, response.StatusCode)
		}
		for _, row := range result.Data {
			rows[row.Guid] = row
		}
	}
	return rows, nil
}

type kubernetesPodBusiness struct {
	WorkloadName string
	Namespace    string
	Groups       []string
}

func kubernetesPodBusinessGroups(pods []kubernetesPod) (map[string]kubernetesPodBusiness, error) {
	result := make(map[string]kubernetesPodBusiness)
	if !models.PluginRunningMode || models.CoreUrl == "" {
		return nil, nil
	}
	seen := make(map[string]bool)
	var workloadIDs []string
	for _, pod := range pods {
		if id := wecubePodWorkload(pod); id != "" && !seen[id] {
			workloadIDs = append(workloadIDs, id)
			seen[id] = true
		}
	}
	if len(workloadIDs) == 0 {
		return result, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	token := models.GetCoreToken()
	workloads, err := queryKubernetesCMDB(ctx, models.CoreUrl, token, "k8s_workload", workloadIDs)
	if err != nil {
		return nil, err
	}
	var unitIDs, namespaceIDs []string
	unitSeen, namespaceSeen := make(map[string]bool), make(map[string]bool)
	for _, workload := range workloads {
		if workload.Unit != "" && !unitSeen[workload.Unit] {
			unitIDs = append(unitIDs, workload.Unit)
			unitSeen[workload.Unit] = true
		}
		if workload.Namespace != "" && !namespaceSeen[workload.Namespace] {
			namespaceIDs = append(namespaceIDs, workload.Namespace)
			namespaceSeen[workload.Namespace] = true
		}
	}
	units, err := queryKubernetesCMDB(ctx, models.CoreUrl, token, "unit", unitIDs)
	if err != nil {
		return nil, err
	}
	namespaces, err := queryKubernetesCMDB(ctx, models.CoreUrl, token, "k8s_namespace", namespaceIDs)
	if err != nil {
		return nil, err
	}
	var groupIDs []string
	for _, unit := range units {
		groupIDs = append(groupIDs, unit.Guid, unit.Subsystem)
	}
	var groups []models.ServiceGroupTable
	if len(groupIDs) > 0 {
		err = x.Table("service_group").Cols("guid").In("guid", groupIDs).Find(&groups)
		if err != nil {
			return nil, err
		}
	}
	registered := make(map[string]bool, len(groups))
	for _, group := range groups {
		registered[group.Guid] = true
	}
	for id, workload := range workloads {
		link := kubernetesPodBusiness{WorkloadName: workload.Name, Namespace: namespaces[workload.Namespace].Name}
		unit := units[workload.Unit]
		for _, group := range []string{unit.Guid, unit.Subsystem} {
			if registered[group] {
				link.Groups = append(link.Groups, group)
			}
		}
		result[id] = link
	}
	return result, nil
}

func syncKubernetesPodBusiness(endpointID string, groups []string) error {
	var existing []models.EndpointServiceRelTable
	if err := x.SQL(`select guid,service_group from endpoint_service_rel
		where endpoint=? and left(guid,?)=?`, endpointID, len(kubernetesBusinessRelationPrefix),
		kubernetesBusinessRelationPrefix).Find(&existing); err != nil {
		return err
	}
	desired := make(map[string]bool, len(groups))
	for _, group := range groups {
		desired[group] = true
	}
	var actions []*Action
	for _, relation := range existing {
		if desired[relation.ServiceGroup] {
			delete(desired, relation.ServiceGroup)
		} else {
			actions = append(actions, &Action{Sql: "delete from endpoint_service_rel where guid=?", Param: []interface{}{relation.Guid}})
		}
	}
	for group := range desired {
		relationID := kubernetesBusinessRelationPrefix + kubernetesLogID(endpointID, group)
		actions = append(actions, &Action{Sql: `insert into endpoint_service_rel(guid,endpoint,service_group)
			select ?,?,? where not exists (select 1 from endpoint_service_rel where endpoint=? and service_group=?)
			on duplicate key update guid=values(guid)`, Param: []interface{}{relationID, endpointID, group, endpointID, group}})
	}
	if len(actions) == 0 {
		return nil
	}
	return Transaction(actions)
}
