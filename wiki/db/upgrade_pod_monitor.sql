-- 仅更新未被修改的内置 Pod CPU 和内存公式。
UPDATE metric SET prom_expr='sum by (job, namespace, pod) (rate(container_cpu_usage_seconds_total{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"}[60s])) * 100',update_time=NOW()
WHERE guid='pod_cpu_used_percent__pod' AND BINARY prom_expr='sum by (pod,job)(rate(container_cpu_usage_seconds_total{pod="$pod",job="k8s-cadvisor-$k8s_cluster"}[60s])*100)';
UPDATE metric SET prom_expr='(sum by (job, namespace, pod) (container_memory_working_set_bytes{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"}) * 100 / sum by (job, namespace, pod) (container_spec_memory_limit_bytes{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"} and container_memory_working_set_bytes{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"})) unless on (job, namespace, pod) (container_memory_working_set_bytes{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"} unless ((container_spec_memory_limit_bytes{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"} > 0) < 9223372036854771712))',update_time=NOW()
WHERE guid='pod_mem_used_percent__pod' AND BINARY prom_expr='100-(sum by (pod,job)(container_memory_usage_bytes{pod="$pod",job="k8s-cadvisor-$k8s_cluster"})/sum by (pod,job)(container_memory_max_usage_bytes{pod="$pod",job="k8s-cadvisor-$k8s_cluster"}))*100';

-- 补齐集群默认视图，供未登记的 Pod 从健康告警跳转。
INSERT INTO dashboard(dashboard_type,search_enable,search_id,panels_group,panels_param)
SELECT 'k8s',1,1,GREATEST((SELECT MAX(panels_group) FROM dashboard),(SELECT MAX(group_id) FROM panel))+1,'endpoint={endpoint}'
WHERE NOT EXISTS (SELECT 1 FROM dashboard WHERE dashboard_type='k8s');

-- 集群和 Pod 各挂一个健康页签，共用一组图表。重复升级时复用原图组。
SET @pod_health_group = COALESCE(
  (SELECT MIN(p.chart_group) FROM panel p JOIN dashboard d ON d.panels_group=p.group_id
   WHERE d.dashboard_type IN ('pod','k8s') AND p.title='Pod Health' AND p.service_group IS NULL),
  GREATEST((SELECT MAX(group_id) FROM chart),(SELECT MAX(chart_group) FROM panel))+1);
INSERT INTO panel(group_id,title,chart_group)
SELECT DISTINCT d.panels_group,'Pod Health',@pod_health_group FROM dashboard d
WHERE d.dashboard_type IN ('pod','k8s') AND d.panels_group>0
  AND NOT EXISTS (SELECT 1 FROM panel WHERE group_id=d.panels_group AND chart_group=@pod_health_group);

-- 默认健康视图只展示四项指标，崩溃和镜像拉取失败告警保留。
INSERT INTO chart(group_id,metric,url,title,agg_type)
SELECT @pod_health_group,m.metric,'/dashboard/chart',COALESCE(s.name,m.metric),'max'
FROM metric m LEFT JOIN alarm_strategy s ON s.guid=CONCAT('strategy_',m.metric)
WHERE m.monitor_type='k8s' AND m.service_group IS NULL AND m.metric IN
  ('k8s_pod_not_ready','k8s_pod_pending','k8s_pod_failed','k8s_pod_container_restarts_15m')
  AND NOT EXISTS (SELECT 1 FROM chart WHERE group_id=@pod_health_group AND metric=m.metric);

UPDATE endpoint_group SET display_name='default_k8s_group',update_time=NOW()
WHERE guid='default_k8s_group' AND monitor_type='k8s' AND BINARY display_name='Kubernetes';

DELETE c FROM chart c
JOIN panel p ON p.chart_group=c.group_id
JOIN dashboard d ON d.panels_group=p.group_id
WHERE d.dashboard_type IN ('pod','k8s') AND p.title='Pod Health' AND p.service_group IS NULL
  AND c.metric IN ('k8s_pod_crash_loop','k8s_pod_image_pull_error');

-- pod.memory 展示工作集用量。仅将旧版按 Pod IP 匹配的兼容公式升级为按命名空间查询。
INSERT INTO metric(guid,metric,monitor_type,prom_expr,create_user,update_user,create_time,update_time)
VALUES ('pod_mem_working_set_mib__pod','pod_mem_working_set_mib','pod',
  'sum by (job, namespace, pod) (container_memory_working_set_bytes{pod="$pod",namespace="$k8s_namespace",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"}) / 1048576','system','system',NOW(),NOW())
ON DUPLICATE KEY UPDATE prom_expr=IF(BINARY prom_expr=
  'sum by (job, namespace, pod) (container_memory_working_set_bytes{pod="$pod",job="k8s-cadvisor-$k8s_cluster",container!="",container!~"POD|sandbox"}) / 1048576 and on (namespace, pod) kube_pod_info{job="k8s-state-metrics",pod="$pod",pod_ip="$ip"}',
  VALUES(prom_expr),prom_expr);

UPDATE chart c JOIN panel p ON p.chart_group=c.group_id JOIN dashboard d ON d.panels_group=p.group_id
SET c.metric='pod_mem_working_set_mib',c.unit='MiB'
WHERE d.dashboard_type='pod' AND p.title='pod' AND p.service_group IS NULL
  AND c.title='pod.memory' AND c.metric='pod_mem_used_percent' AND c.unit='%';
