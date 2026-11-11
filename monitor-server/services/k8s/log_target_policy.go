package k8s

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

// LogTargetPolicyKey identifies an automatic log target independently of its
// current node and runtime Pod/workload UIDs. Cluster is supplied by the store.
type LogTargetPolicyKey struct {
	Namespace, WorkloadType, WorkloadName, PodName, Container string
}

type LogTargetPolicy struct {
	ID           string    `json:"id"`
	Rules        []LogRule `json:"rules"`
	ExcludeGlobs []string  `json:"excludeGlobs"`
}

type LogTargetPolicies map[LogTargetPolicyKey]LogTargetPolicy

// A node editor may outlive a discovery scan. Reject stale saves instead of
// recreating an assignment on the old node or overwriting the rebuilt Pod.
func validateLogPolicyEdit(configs map[string]LogAgentConfig, node string, target LogTarget, policies LogTargetPolicies) error {
	key, eligible := logTargetPolicyKey(target)
	if _, exists := policies[key]; !eligible || !exists {
		return nil
	}
	found := false
	for currentNode, config := range configs {
		for _, current := range config.Targets {
			currentKey, eligible := logTargetPolicyKey(current)
			if !eligible || currentKey != key {
				continue
			}
			if currentNode != node || current.PodUID != target.PodUID || current.ID != target.ID {
				return ErrConflict
			}
			found = true
		}
	}
	if !found {
		return ErrConflict
	}
	return nil
}

// Keep manually defined targets and OTLP metric files on their existing path.
func logTargetPolicyKey(t LogTarget) (LogTargetPolicyKey, bool) {
	key := LogTargetPolicyKey{t.Namespace, t.WorkloadType, t.WorkloadName, t.PodName, t.Container}
	return key, t.Format == "" && (strings.HasPrefix(t.ID, "cmdb-") || strings.HasPrefix(t.ID, "k8s-log-")) && key.Namespace != "" && key.WorkloadType != "" && key.WorkloadName != "" && key.PodName != "" && key.Container != ""
}

func policyFromLogTarget(t LogTarget) LogTargetPolicy {
	t = cloneLogAgentConfig(LogAgentConfig{Targets: []LogTarget{t}}).Targets[0]
	return LogTargetPolicy{ID: t.ID, Rules: t.Rules, ExcludeGlobs: t.ExcludeGlobs}
}

func (policies LogTargetPolicies) apply(target LogTarget) LogTarget {
	key, eligible := logTargetPolicyKey(target)
	if policy, exists := policies[key]; eligible && exists {
		target.ID, target.Rules, target.ExcludeGlobs = policy.ID, policy.Rules, policy.ExcludeGlobs
		target = cloneLogAgentConfig(LogAgentConfig{Targets: []LogTarget{target}}).Targets[0]
	}
	return target
}

// Only seed missing policies. Discovery and revocation must never overwrite a
// user save, including an intentionally empty rule or file exclusion list.
func (policies LogTargetPolicies) backfill(configs map[string]LogAgentConfig) error {
	candidates := LogTargetPolicies{}
	for _, config := range configs {
		for _, target := range config.Targets {
			key, eligible := logTargetPolicyKey(target)
			if _, exists := policies[key]; !eligible || exists {
				continue
			}
			policy := policyFromLogTarget(target)
			if previous, exists := candidates[key]; exists && !sameLogTargetPolicy(previous, policy) {
				return errors.New("conflicting log target policies in existing node configurations")
			}
			candidates[key] = policy
		}
	}
	for key, policy := range candidates {
		policies[key] = policy
	}
	return nil
}

func sameLogTargetPolicy(a, b LogTargetPolicy) bool {
	return sameLogTargets([]LogTarget{{ID: a.ID, Rules: a.Rules, ExcludeGlobs: a.ExcludeGlobs}}, []LogTarget{{ID: b.ID, Rules: b.Rules, ExcludeGlobs: b.ExcludeGlobs}})
}

func loadLogTargetPolicies(ctx context.Context, tx *sql.Tx, cluster string) (LogTargetPolicies, error) {
	rows, err := tx.QueryContext(ctx, "SELECT namespace,workload_type,workload_name,pod_name,container_name,policy FROM k8s_log_target_policy WHERE cluster_id=? ORDER BY namespace,workload_type,workload_name,pod_name,container_name FOR UPDATE", cluster)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	policies := LogTargetPolicies{}
	for rows.Next() {
		var key LogTargetPolicyKey
		var policy LogTargetPolicy
		var raw []byte
		if err = rows.Scan(&key.Namespace, &key.WorkloadType, &key.WorkloadName, &key.PodName, &key.Container, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &policy); err != nil {
			return nil, errors.New("invalid stored log target policy")
		}
		if err = validateLogTargetPolicy(key, policy); err != nil {
			return nil, err
		}
		policies[key] = policy
	}
	return policies, rows.Err()
}

func validateLogTargetPolicy(key LogTargetPolicyKey, policy LogTargetPolicy) error {
	if len(key.Namespace) > 63 || !namespacePattern.MatchString(key.Namespace) || key.WorkloadType == "" || len(key.WorkloadType) > 32 || len(key.WorkloadName) > 253 || !nodeNamePattern.MatchString(key.WorkloadName) || len(key.PodName) > 253 || !nodeNamePattern.MatchString(key.PodName) || len(key.Container) > 63 || !namespacePattern.MatchString(key.Container) {
		return errors.New("invalid log target policy identity")
	}
	return ValidateLogAgentConfig(LogAgentConfig{Version: 1, Targets: []LogTarget{{ID: policy.ID, Namespace: key.Namespace, PodUID: "policy", Directory: "logs", Glob: "*.log", Start: "end", Rules: policy.Rules, ExcludeGlobs: policy.ExcludeGlobs}}})
}

func saveLogTargetPolicies(ctx context.Context, tx *sql.Tx, cluster string, original, updated LogTargetPolicies) error {
	keys := make([]LogTargetPolicyKey, 0, len(updated))
	for key, policy := range updated {
		if previous, exists := original[key]; !exists || !sameLogTargetPolicy(previous, policy) {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		return strings.Join([]string{a.Namespace, a.WorkloadType, a.WorkloadName, a.PodName, a.Container}, "\x00") < strings.Join([]string{b.Namespace, b.WorkloadType, b.WorkloadName, b.PodName, b.Container}, "\x00")
	})
	for _, key := range keys {
		policy := updated[key]
		if err := validateLogTargetPolicy(key, policy); err != nil {
			return err
		}
		raw, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO k8s_log_target_policy(cluster_id,namespace,workload_type,workload_name,pod_name,container_name,policy,updated_at) VALUES(?,?,?,?,?,?,?,CURRENT_TIMESTAMP(6)) ON DUPLICATE KEY UPDATE policy=VALUES(policy),updated_at=VALUES(updated_at)", cluster, key.Namespace, key.WorkloadType, key.WorkloadName, key.PodName, key.Container, string(raw)); err != nil {
			return err
		}
	}
	return nil
}
