package k8s

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

// Apply both Kubernetes migrations to a disposable MySQL 8 database first.
func TestMySQLLogTargetPolicyUpgradeAndConcurrentMigration(t *testing.T) {
	dsn := os.Getenv("MONITOR_K8S_TEST_DSN")
	if dsn == "" {
		t.Skip("MONITOR_K8S_TEST_DSN requires a disposable migrated MySQL 8 database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store := Store{DB: db}
	cluster := "log-policy-integration-test"
	defer db.Exec("DELETE FROM k8s_metric_source WHERE cluster_id=?", cluster)
	defer db.Exec("DELETE FROM k8s_namespace_source WHERE cluster_id=?", cluster)
	defer db.Exec("DELETE FROM k8s_alert_rule WHERE cluster_id=?", cluster)
	defer db.Exec("DELETE FROM k8s_log_agent_config WHERE cluster_id=?", cluster)
	defer db.Exec("DELETE FROM k8s_log_target_policy WHERE cluster_id=?", cluster)
	if err = (ClusterStore{Store: store}).Save(ctx, Registration{ClusterID: cluster, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	target := policyTestTarget()
	if err = store.Save(ctx, Registration{ClusterID: cluster, Namespace: target.Namespace, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Seed the pre-upgrade format; no durable policy exists yet.
	raw, err := EncodeLogAgentConfig(LogAgentConfig{Version: 4, Targets: []LogTarget{target}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "INSERT INTO k8s_log_agent_config(cluster_id,node_name,version,config,updated_at) VALUES(?,?,?,?,CURRENT_TIMESTAMP(6))", cluster, "node-a", 4, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err = reconcileLogAgents(ctx, store, cluster, target.Namespace, &Snapshot{}); err != nil {
		t.Fatal(err)
	}
	var savedRaw []byte
	if err = db.QueryRowContext(ctx, "SELECT policy FROM k8s_log_target_policy WHERE cluster_id=?", cluster).Scan(&savedRaw); err != nil {
		t.Fatal(err)
	}
	var policy LogTargetPolicy
	if err = json.Unmarshal(savedRaw, &policy); err != nil || !sameLogTargetPolicy(policy, policyFromLogTarget(target)) {
		t.Fatalf("upgrade did not preserve existing rules: %+v %v", policy, err)
	}
	generated := policyTestTarget()
	generated.ID, generated.Rules, generated.PodUID = "k8s-log-orders", DefaultLogRules(), "pod-new"
	ConfigureLogTargetResolver(fixedLogResolver{target: generated})
	t.Cleanup(func() { ConfigureLogTargetResolver(nil) })
	snapshot := &Snapshot{Containers: []Container{{Key: ObjectKey{Namespace: target.Namespace, WorkloadType: target.WorkloadType, WorkloadName: target.WorkloadName, PodName: target.PodName, ContainerName: target.Container}, PodUID: "pod-new", Node: "node-b", InstanceID: "instance-a"}}}
	// A new Store proves recovery uses persisted data rather than process memory.
	restarted := Store{DB: db}
	if err = reconcileLogAgents(ctx, restarted, cluster, target.Namespace, snapshot); err != nil {
		t.Fatal(err)
	}
	config, err := restarted.GetLogAgentConfig(ctx, cluster, "node-b")
	if err != nil || len(config.Targets) != 2 || !sameLogTargetPolicy(policyFromLogTarget(config.Targets[0]), policyFromLogTarget(target)) {
		t.Fatalf("rebuilt Pod did not recover its rules: %+v %v", config, err)
	}
	// A manual save and a cross-node discovery may race. The save either commits
	// first and follows the Pod, or loses the race and must return a conflict.
	incoming := cloneLogAgentConfig(config)
	incoming.Version++
	incoming.Targets[0].Rules[0].Exclude = nil
	incoming.Targets[0].ExcludeGlobs = nil
	snapshot.Containers[0].Node, snapshot.Containers[0].PodUID = "node-c", "pod-next"
	generated.PodUID = "pod-next"
	ConfigureLogTargetResolver(fixedLogResolver{target: generated})
	start := make(chan struct{})
	saveResult, scanResult := make(chan error, 1), make(chan error, 1)
	go func() { <-start; saveResult <- store.SaveLogAgentConfig(ctx, cluster, "node-b", incoming) }()
	go func() { <-start; scanResult <- reconcileLogAgents(ctx, restarted, cluster, target.Namespace, snapshot) }()
	close(start)
	saveErr, scanErr := <-saveResult, <-scanResult
	if scanErr != nil || (saveErr != nil && !errors.Is(saveErr, ErrConflict)) {
		t.Fatalf("concurrent save/migration: save=%v scan=%v", saveErr, scanErr)
	}
	old, err := store.GetLogAgentConfig(ctx, cluster, "node-b")
	if err != nil || len(old.Targets) != 0 {
		t.Fatalf("old node retained a target: %+v %v", old, err)
	}
	current, err := restarted.GetLogAgentConfig(ctx, cluster, "node-c")
	if err != nil || len(current.Targets) != 2 {
		t.Fatalf("new node lost targets: %+v %v", current, err)
	}
	want := policyFromLogTarget(target)
	if saveErr == nil {
		want = policyFromLogTarget(incoming.Targets[0])
		want.Rules[0].Version = 4
	}
	if !sameLogTargetPolicy(policyFromLogTarget(current.Targets[0]), want) {
		t.Fatalf("concurrent migration lost the committed policy: %+v", current)
	}
}
