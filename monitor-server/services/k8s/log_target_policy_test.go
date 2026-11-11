package k8s

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func policyTestTarget() LogTarget {
	return LogTarget{ID: "cmdb-orders", Namespace: "scope-a", WorkloadType: "StatefulSet", WorkloadName: "orders", PodName: "orders-0", Container: "app", PodUID: "pod-old", Directory: "logs", Glob: "*.log", Start: "end", ExcludeGlobs: []string{"archive*.log"}, Rules: []LogRule{{ID: "default-error", Version: 3, Mode: "literal", Pattern: "ERROR", Exclude: []LogExclusion{{Mode: "literal", Pattern: "expected failure"}}}}}
}

func TestLogConfigBackfillsRulesBeforeRemovingMissingPod(t *testing.T) {
	target := policyTestTarget()
	steps := logStoreReadSteps(t, true, []string{"scope-a"}, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
	steps = append(steps,
		logStoreStep{match: "INSERT INTO k8s_log_target_policy", check: func(args []driver.NamedValue) {
			var saved struct {
				Rules        []LogRule `json:"rules"`
				ExcludeGlobs []string  `json:"excludeGlobs"`
			}
			raw, ok := args[len(args)-1].Value.(string)
			if !ok || json.Unmarshal([]byte(raw), &saved) != nil || len(saved.Rules) != 1 || saved.Rules[0].Version != 3 || len(saved.Rules[0].Exclude) != 1 || len(saved.ExcludeGlobs) != 1 {
				t.Fatalf("custom rules not archived before cleanup: %+v", args)
			}
		}},
		logStoreStep{match: "INSERT INTO k8s_log_agent_config"},
	)
	store, script := newLogStoreTest(t, steps)
	if err := reconcileLogAgents(context.Background(), store, "cluster-a", "scope-a", &Snapshot{}); err != nil {
		t.Fatal(err)
	}
	if !script.committed {
		t.Fatal("policy backfill and target cleanup did not commit together")
	}
}

func TestLogConfigBackfillFailurePreventsTargetCleanup(t *testing.T) {
	target := policyTestTarget()
	steps := logStoreReadSteps(t, true, nil, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
	writeErr := errors.New("policy storage unavailable")
	steps = append(steps,
		logStoreStep{match: "INSERT INTO k8s_log_target_policy", err: writeErr},
	)
	store, script := newLogStoreTest(t, steps)
	_, err := store.GetLogAgentConfig(context.Background(), "cluster-a", "node-a")
	if !errors.Is(err, writeErr) || script.committed || !script.rolledBack {
		t.Fatalf("failed backfill must roll back cleanup: %v", err)
	}
}

type policyLogPersistence struct {
	*fakePersistence
	policies LogTargetPolicies
}

func (s *policyLogPersistence) UpdateLogAgentConfigsWithPolicies(_ context.Context, _ string, update func(map[string]LogAgentConfig, LogTargetPolicies) (map[string]LogAgentConfig, error)) error {
	if s.policies == nil {
		s.policies = LogTargetPolicies{}
	}
	if err := s.policies.backfill(s.configs); err != nil {
		return err
	}
	next, err := update(cloneLogAgentConfigs(s.configs), s.policies)
	if err == nil {
		s.configs = next
	}
	return err
}

func TestAutomaticLogRulesSurvivePodRecreation(t *testing.T) {
	for _, gap := range []string{"missing", "unscheduled"} {
		for _, destination := range []string{"node-a", "node-b"} {
			for _, empty := range []bool{false, true} {
				t.Run(gap+"/"+destination+"/empty="+map[bool]string{false: "false", true: "true"}[empty], func(t *testing.T) {
					target := policyTestTarget()
					if empty {
						target.Rules, target.ExcludeGlobs = nil, nil
					}
					store := &policyLogPersistence{fakePersistence: &fakePersistence{configs: map[string]LogAgentConfig{"node-a": {Version: 4, Targets: []LogTarget{target}}}}}
					generated := policyTestTarget()
					generated.ID, generated.PodUID = "k8s-log-orders", "pod-new"
					generated.Rules, generated.ExcludeGlobs = DefaultLogRules(), DefaultLogExcludeGlobs()
					ConfigureLogTargetResolver(fixedLogResolver{target: generated})
					t.Cleanup(func() { ConfigureLogTargetResolver(nil) })
					container := Container{Key: ObjectKey{Namespace: target.Namespace, WorkloadType: target.WorkloadType, WorkloadName: target.WorkloadName, PodName: target.PodName, ContainerName: target.Container}, PodUID: "pod-new", InstanceID: "instance-a"}
					snapshot := &Snapshot{}
					if gap == "unscheduled" {
						snapshot.Containers = []Container{container}
					}
					if err := reconcileLogAgents(context.Background(), store, "cluster-a", target.Namespace, snapshot); err != nil {
						t.Fatal(err)
					}
					for node, config := range store.configs {
						if len(config.Targets) != 0 {
							t.Fatalf("inactive Pod still assigned to %s", node)
						}
					}
					// A new manager/store instance reuses only persisted data.
					store = &policyLogPersistence{fakePersistence: &fakePersistence{configs: cloneLogAgentConfigs(store.configs)}, policies: store.policies}
					container.Node = destination
					snapshot.Containers = []Container{container}
					if err := reconcileLogAgents(context.Background(), store, "cluster-a", target.Namespace, snapshot); err != nil {
						t.Fatal(err)
					}
					var restored *LogTarget
					for _, candidate := range store.configs[destination].Targets {
						if candidate.Format == "" {
							copy := candidate
							restored = &copy
						}
					}
					if restored == nil || restored.ID != target.ID || !reflect.DeepEqual(restored.Rules, target.Rules) || !reflect.DeepEqual(restored.ExcludeGlobs, target.ExcludeGlobs) || restored.PodUID != "pod-new" {
						t.Fatalf("custom policy lost after %s gap: %+v", gap, restored)
					}
					before := cloneLogAgentConfigs(store.configs)
					if err := reconcileLogAgents(context.Background(), store, "cluster-a", target.Namespace, snapshot); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(before, store.configs) {
						t.Fatal("unchanged discovery changed config or rule versions")
					}
				})
			}
		}
	}
}

func logPolicyReadStep(t *testing.T, target LogTarget) logStoreStep {
	t.Helper()
	raw, err := json.Marshal(policyFromLogTarget(target))
	if err != nil {
		t.Fatal(err)
	}
	return logStoreStep{match: "FROM k8s_log_target_policy", columns: []string{"namespace", "workload_type", "workload_name", "pod_name", "container_name", "policy"}, rows: [][]driver.Value{{target.Namespace, target.WorkloadType, target.WorkloadName, target.PodName, target.Container, raw}}}
}

func TestLogPolicyManualSaveUpdatesRulesAndPreservesEmptyExclusions(t *testing.T) {
	for _, action := range []string{"exclude", "clear-exclude", "reset", "clear-rules", "file-exclude-only"} {
		t.Run(action, func(t *testing.T) {
			original := policyTestTarget()
			incoming := cloneLogAgentConfig(LogAgentConfig{Version: 5, Targets: []LogTarget{original}})
			wantVersion := uint64(4)
			switch action {
			case "exclude":
				incoming.Targets[0].Rules[0].Exclude = append(incoming.Targets[0].Rules[0].Exclude, LogExclusion{Mode: "literal", Pattern: "another expected failure"})
			case "clear-exclude":
				incoming.Targets[0].Rules[0].Exclude = nil
				incoming.Targets[0].ExcludeGlobs = nil
			case "reset":
				incoming.Targets[0].Rules = DefaultLogRules()
				incoming.Targets[0].ExcludeGlobs = DefaultLogExcludeGlobs()
			case "clear-rules":
				incoming.Targets[0].Rules = nil
			case "file-exclude-only":
				incoming.Targets[0].ExcludeGlobs = []string{"other*.log"}
				wantVersion = 3
			}
			steps := logStoreReadSteps(t, true, []string{original.Namespace}, LogAgentConfig{Version: 4, Targets: []LogTarget{original}})
			steps[len(steps)-1] = logPolicyReadStep(t, original)
			steps = append(steps, logStoreStep{match: "INSERT INTO k8s_log_target_policy", check: func(args []driver.NamedValue) {
				var saved LogTargetPolicy
				raw, ok := args[len(args)-1].Value.(string)
				if !ok || json.Unmarshal([]byte(raw), &saved) != nil {
					t.Fatal("invalid policy JSON binding")
				}
				want := policyFromLogTarget(incoming.Targets[0])
				if len(want.Rules) > 0 {
					want.Rules[0].Version = wantVersion
				}
				if !sameLogTargetPolicy(saved, want) {
					t.Fatalf("manual save did not persist rule intent: %+v", saved)
				}
			}}, logStoreStep{match: "INSERT INTO k8s_log_agent_config"})
			store, script := newLogStoreTest(t, steps)
			if err := store.SaveLogAgentConfig(context.Background(), "cluster-a", "node-a", incoming); err != nil || !script.committed {
				t.Fatalf("manual save failed: %v", err)
			}
		})
	}
}

func TestLogPolicyBackfillDoesNotOverwriteSavedRules(t *testing.T) {
	target := policyTestTarget()
	saved := policyTestTarget()
	saved.Rules, saved.ExcludeGlobs = nil, nil
	steps := logStoreReadSteps(t, true, []string{target.Namespace}, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
	steps[len(steps)-1] = logPolicyReadStep(t, saved)
	store, script := newLogStoreTest(t, steps)
	if _, err := store.GetLogAgentConfig(context.Background(), "cluster-a", "node-a"); err != nil || !script.committed {
		t.Fatalf("backfill overwrote an existing policy: %v", err)
	}
}

func TestLogPolicyAndConfigRollBackTogether(t *testing.T) {
	target := policyTestTarget()
	steps := logStoreReadSteps(t, true, []string{target.Namespace}, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
	writeErr := errors.New("config write unavailable")
	steps = append(steps, logStoreStep{match: "INSERT INTO k8s_log_target_policy"}, logStoreStep{match: "INSERT INTO k8s_log_agent_config", err: writeErr})
	store, script := newLogStoreTest(t, steps)
	err := reconcileLogAgents(context.Background(), store, "cluster-a", target.Namespace, &Snapshot{})
	if !errors.Is(err, writeErr) || script.committed || !script.rolledBack {
		t.Fatalf("policy committed without config: %v", err)
	}
}

func TestLogPolicyRejectsEditorForMovedOrRecreatedPod(t *testing.T) {
	for _, state := range []string{"moved", "recreated", "missing"} {
		t.Run(state, func(t *testing.T) {
			old := policyTestTarget()
			active := policyTestTarget()
			active.PodUID = "pod-new"
			current := LogAgentConfig{Version: 4, Targets: []LogTarget{active}}
			if state == "missing" {
				current.Targets = nil
			}
			steps := logStoreReadSteps(t, true, []string{old.Namespace}, current)
			if state == "moved" {
				steps[2].rows[0][0] = "node-b"
			}
			steps[len(steps)-1] = logPolicyReadStep(t, old)
			store, script := newLogStoreTest(t, steps)
			incoming := LogAgentConfig{Version: 5, Targets: []LogTarget{old}}
			if state == "moved" {
				incoming.Version = 1
			}
			incoming.Targets[0].Rules[0].Exclude = nil
			if err := store.SaveLogAgentConfig(context.Background(), "cluster-a", "node-a", incoming); !errors.Is(err, ErrConflict) || script.committed || !script.rolledBack {
				t.Fatalf("stale editor resurrected old runtime target: %v", err)
			}
		})
	}
}

func TestLogPolicyDoesNotApplyAcrossReplicasOrNamespaces(t *testing.T) {
	target := policyTestTarget()
	policies := LogTargetPolicies{}
	if err := policies.backfill(map[string]LogAgentConfig{"node-a": {Version: 1, Targets: []LogTarget{target}}}); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"namespace", "workload", "pod", "container", "format"} {
		other := policyTestTarget()
		switch field {
		case "namespace":
			other.Namespace = "scope-b"
		case "workload":
			other.WorkloadName = "other"
		case "pod":
			other.PodName = "orders-1"
		case "container":
			other.Container = "sidecar"
		case "format":
			other.Format = "otlp_metric"
		}
		other.Rules, other.ExcludeGlobs = nil, nil
		if got := policies.apply(other); len(got.Rules) != 0 || len(got.ExcludeGlobs) != 0 {
			t.Fatalf("policy applied to a different %s", field)
		}
	}
}

func TestLogPolicyRestoresThroughStoreAfterRuntimeCleanup(t *testing.T) {
	target := policyTestTarget()
	steps := logStoreReadSteps(t, true, []string{target.Namespace}, LogAgentConfig{Version: 5})
	steps[len(steps)-1] = logPolicyReadStep(t, target)
	steps = append(steps, logStoreStep{match: "INSERT INTO k8s_log_agent_config", check: func(args []driver.NamedValue) {
		if args[1].Value != "node-b" {
			t.Fatalf("restored target assigned to wrong node: %+v", args)
		}
		var config LogAgentConfig
		if err := json.Unmarshal([]byte(args[3].Value.(string)), &config); err != nil {
			t.Fatal(err)
		}
		if config.Version != 1 || len(config.Targets) != 2 {
			t.Fatalf("unexpected restored config: %+v", config)
		}
		for _, restored := range config.Targets {
			if restored.Format == "" && (restored.ID != target.ID || restored.PodUID != "pod-new" || !sameLogTargetPolicy(policyFromLogTarget(restored), policyFromLogTarget(target))) {
				t.Fatalf("durable rule not restored: %+v", restored)
			}
		}
	}})
	store, script := newLogStoreTest(t, steps)
	generated := policyTestTarget()
	generated.ID, generated.PodUID, generated.Rules = "k8s-log-orders", "pod-new", DefaultLogRules()
	ConfigureLogTargetResolver(fixedLogResolver{target: generated})
	t.Cleanup(func() { ConfigureLogTargetResolver(nil) })
	snapshot := &Snapshot{Containers: []Container{{Key: ObjectKey{Namespace: target.Namespace, WorkloadType: target.WorkloadType, WorkloadName: target.WorkloadName, PodName: target.PodName, ContainerName: target.Container}, Node: "node-b", PodUID: "pod-new", InstanceID: "instance-a"}}}
	if err := reconcileLogAgents(context.Background(), store, "cluster-a", target.Namespace, snapshot); err != nil || !script.committed {
		t.Fatalf("store-backed reconciliation failed: %v", err)
	}
}

func TestLogPolicyBackfillRejectsConflictingLegacyRules(t *testing.T) {
	target := policyTestTarget()
	other := policyTestTarget()
	other.Rules[0].Exclude = nil
	policies := LogTargetPolicies{}
	err := policies.backfill(map[string]LogAgentConfig{"node-a": {Version: 1, Targets: []LogTarget{target}}, "node-b": {Version: 2, Targets: []LogTarget{other}}})
	if err == nil || len(policies) != 0 {
		t.Fatal("conflicting legacy definitions must not be silently selected")
	}
}

func TestDurableLogPolicyDoesNotChangeMetricTargetIdentity(t *testing.T) {
	target := policyTestTarget()
	store := &policyLogPersistence{fakePersistence: &fakePersistence{configs: map[string]LogAgentConfig{"node-a": {Version: 4, Targets: []LogTarget{target}}}}}
	generated := policyTestTarget()
	generated.ID, generated.Rules = "k8s-log-orders", DefaultLogRules()
	ConfigureLogTargetResolver(fixedLogResolver{target: generated})
	t.Cleanup(func() { ConfigureLogTargetResolver(nil) })
	snapshot := &Snapshot{Containers: []Container{{Key: ObjectKey{Namespace: target.Namespace, WorkloadType: target.WorkloadType, WorkloadName: target.WorkloadName, PodName: target.PodName, ContainerName: target.Container}, Node: "node-a", PodUID: target.PodUID, InstanceID: "instance-a"}}}
	if err := reconcileLogAgents(context.Background(), store, "cluster-a", target.Namespace, snapshot); err != nil {
		t.Fatal(err)
	}
	if len(store.configs["node-a"].Targets) != 2 {
		t.Fatal("expected ordinary and metric targets")
	}
	for _, got := range store.configs["node-a"].Targets {
		if got.Format == "otlp_metric" {
			if got.ID != generated.ID+"-metric" || len(got.Rules) != 0 || len(got.ExcludeGlobs) != 0 || got.Glob != "*_metric.log" {
				t.Fatalf("ordinary policy changed metric target generation: %+v", got)
			}
		} else if !sameLogTargetPolicy(policyFromLogTarget(got), policyFromLogTarget(target)) {
			t.Fatal("ordinary target did not retain its custom policy")
		}
	}
}

func TestLogPolicyLeavesManualAndMetricSavesUnchanged(t *testing.T) {
	for _, format := range []string{"", "otlp_metric"} {
		t.Run("format="+format, func(t *testing.T) {
			target := policyTestTarget()
			target.ID = "manual-orders"
			if format != "" {
				target.ID, target.Format, target.Glob, target.Rules = "cmdb-orders-metric", format, "*_metric.log", nil
			}
			incoming := cloneLogAgentConfig(LogAgentConfig{Version: 5, Targets: []LogTarget{target}})
			incoming.Targets[0].ExcludeGlobs = []string{"other*.log"}
			if format == "" {
				incoming.Targets[0].Rules[0].Exclude = nil
			}
			steps := logStoreReadSteps(t, true, []string{target.Namespace}, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
			// A policy for the same Pod must not affect manual IDs or metric files.
			steps[len(steps)-1] = logPolicyReadStep(t, policyTestTarget())
			steps = append(steps, logStoreStep{match: "INSERT INTO k8s_log_agent_config", check: func(args []driver.NamedValue) {
				var got LogAgentConfig
				if err := json.Unmarshal([]byte(args[3].Value.(string)), &got); err != nil {
					t.Fatal(err)
				}
				want := cloneLogAgentConfig(incoming)
				if format == "" {
					want.Targets[0].Rules[0].Version = 4
				}
				if got.Version != 5 || !sameLogTargets(got.Targets, want.Targets) {
					t.Fatalf("original save behavior changed: %+v", got)
				}
			}})
			store, script := newLogStoreTest(t, steps)
			if err := store.SaveLogAgentConfig(context.Background(), "cluster-a", "node-a", incoming); err != nil || !script.committed {
				t.Fatalf("save failed: %v", err)
			}
		})
	}
}

func TestLogPolicyDoesNotPreventDisabledScopeRevocation(t *testing.T) {
	for _, disabled := range []string{"cluster", "namespace"} {
		t.Run(disabled, func(t *testing.T) {
			target := policyTestTarget()
			namespaces := []string{target.Namespace}
			if disabled == "namespace" {
				namespaces = nil
			}
			steps := logStoreReadSteps(t, disabled != "cluster", namespaces, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
			steps = append(steps, logStoreStep{match: "INSERT INTO k8s_log_target_policy"}, logStoreStep{match: "INSERT INTO k8s_log_agent_config", check: func(args []driver.NamedValue) {
				var got LogAgentConfig
				if err := json.Unmarshal([]byte(args[3].Value.(string)), &got); err != nil || got.Version != 5 || len(got.Targets) != 0 {
					t.Fatalf("disabled scope kept active targets: %+v %v", got, err)
				}
			}})
			store, script := newLogStoreTest(t, steps)
			got, err := store.GetLogAgentConfig(context.Background(), "cluster-a", "node-a")
			if err != nil || !script.committed || len(got.Targets) != 0 || got.Version != 5 {
				t.Fatalf("revocation failed: %+v %v", got, err)
			}
		})
	}
}

func TestLogPolicyUnchangedSaveDoesNotResetVersionOrWrite(t *testing.T) {
	target := policyTestTarget()
	steps := logStoreReadSteps(t, true, []string{target.Namespace}, LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
	steps[len(steps)-1] = logPolicyReadStep(t, target)
	store, script := newLogStoreTest(t, steps)
	incoming := cloneLogAgentConfig(LogAgentConfig{Version: 5, Targets: []LogTarget{target}})
	incoming.Targets[0].Rules[0].Version = 99
	if err := store.SaveLogAgentConfig(context.Background(), "cluster-a", "node-a", incoming); err != nil || !script.committed {
		t.Fatalf("unchanged rules must retain the server version without writes: %v", err)
	}
}

func TestLogPolicyNewAutoTargetStillUsesDefaults(t *testing.T) {
	generated := policyTestTarget()
	generated.ID, generated.Rules, generated.ExcludeGlobs = "k8s-log-orders", DefaultLogRules(), DefaultLogExcludeGlobs()
	steps := logStoreReadSteps(t, true, []string{generated.Namespace}, LogAgentConfig{Version: 1})
	steps = append(steps, logStoreStep{match: "INSERT INTO k8s_log_target_policy"}, logStoreStep{match: "INSERT INTO k8s_log_agent_config", check: func(args []driver.NamedValue) {
		var got LogAgentConfig
		if err := json.Unmarshal([]byte(args[3].Value.(string)), &got); err != nil {
			t.Fatal(err)
		}
		if got.Version != 2 || len(got.Targets) != 2 {
			t.Fatalf("default target generation changed: %+v", got)
		}
		for _, target := range got.Targets {
			if target.Format == "" && !sameLogTargetPolicy(policyFromLogTarget(target), policyFromLogTarget(generated)) {
				t.Fatalf("new target did not receive the current defaults: %+v", target)
			}
		}
	}})
	store, script := newLogStoreTest(t, steps)
	ConfigureLogTargetResolver(fixedLogResolver{target: generated})
	t.Cleanup(func() { ConfigureLogTargetResolver(nil) })
	snapshot := &Snapshot{Containers: []Container{{Key: ObjectKey{Namespace: generated.Namespace, WorkloadType: generated.WorkloadType, WorkloadName: generated.WorkloadName, PodName: generated.PodName, ContainerName: generated.Container}, Node: "node-a", PodUID: generated.PodUID, InstanceID: "instance-a"}}}
	if err := reconcileLogAgents(context.Background(), store, "cluster-a", generated.Namespace, snapshot); err != nil || !script.committed {
		t.Fatalf("default discovery failed: %v", err)
	}
}
