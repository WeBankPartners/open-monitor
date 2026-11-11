#@v3.8.0.3-begin@;

-- Durable rules for automatic log targets, independent of Pod/node lifetime.
-- MySQL 8. Additive and safe to re-run; existing rules are backfilled by the
-- server under the cluster configuration lock before runtime target cleanup.
CREATE TABLE IF NOT EXISTS k8s_log_target_policy (
  cluster_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  namespace VARCHAR(63) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  workload_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  workload_name VARCHAR(253) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  pod_name VARCHAR(253) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  container_name VARCHAR(63) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  policy JSON NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (cluster_id,namespace,workload_type,workload_name,pod_name,container_name)
) ENGINE=InnoDB;

#@v3.8.0.3-end@;
