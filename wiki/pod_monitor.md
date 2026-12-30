# Pod 告警与对象视图

## 存量升级

1. 确认已安装 Kubernetes 集群监控、Pod 登记表和六项 kube-state-metrics 健康指标。备份 `endpoint_group`、`endpoint_group_rel`、`metric`、`dashboard`、`panel`、`chart` 和现有规则文件，记录当前未恢复的 Pod 告警及通知接收人。
2. 在同一发布窗口内暂停旧版 Monitor 的规则同步，向 Monitor 库执行 [upgrade_pod_monitor.sql](db/upgrade_pod_monitor.sql)，升级服务端和前端，再同步使用 Pod 资源指标的策略组并重新加载 Prometheus 规则。旧服务端无法正确展开新版规则的命名空间占位符。中英文新装脚本已包含这些变更。
3. 脚本可重复执行。默认视图按 `dashboard`、`panel`、`chart` 三级配置加载。脚本补齐缺失的集群入口，在集群和 Pod 下各挂一个健康页签，共用四张图。保留 CPU 图，将默认 `pod.memory` 图切换到内存工作集（MiB）。只有与原版表达式逐字匹配的内置 CPU 和内存模板会被替换。若下列查询仍显示旧表达式或自定义模板，请逐项复核，避免覆盖业务配置。

```sql
SELECT guid, prom_expr FROM metric
WHERE guid IN ('pod_cpu_used_percent__pod', 'pod_mem_used_percent__pod');
```

4. 检查默认 Pod 组。每个身份完整的已登记成员应有一条 CPU 和一条内存规则，分别限定 cAdvisor 任务、命名空间和完整 Pod 名。缺少关联的成员会记录警告并跳过。空组不匹配任何 Pod。核对对象告警开关、维护窗口、服务组通知和实际接收人，确认旧组规则已退出。19 条 Kubernetes 集群告警规则无需修改。
5. 如需回退，在暂停同步后恢复备份的指标、面板配置和规则，配套回退应用。按告警 ID 核对切换期间的触发和恢复记录。不要按对象组批量关闭。

## K8S 集群自动入组

在「管理员配置 → 采集器 → K8S」添加集群后，Monitor 会创建以集群名显示的监控对象 `k8s_cluster_<集群 ID>`，加入 `default_k8s_group` 并刷新该组的告警规则。可在「监控配置 → 对象组」搜索 `default_k8s_group` 核对成员。升级 SQL 仅将该组原有的内置显示名 `Kubernetes` 改为 `default_k8s_group`，保留自定义名称。

服务启动、编辑集群和每分钟同步时都会补齐缺失的对象及默认组关联。手动移出的已登记集群也会重新加入。升级前请核对该组的告警策略和通知接收人，补入的集群将开始匹配该组的现有规则。

## 计算与展示

- CPU 使用率按单核计算，使用多个核时可以超过 100%。CPU 和内存均排除无容器名的汇总序列以及 `POD`、`sandbox` 序列。
- 默认 `pod.memory` 图使用 `pod_mem_working_set_mib`。按集群、命名空间和 Pod 名筛选，将各容器的 `container_memory_working_set_bytes` 相加后除以 1,048,576，单位为 MiB。未设置内存上限也能显示。
- 告警仍使用 `pod_mem_used_percent`，内存使用率为工作集字节数之和除以对应容器的内存上限之和，再乘 100%。任一有工作集样本的容器缺少有效上限时，该 Pod 不产生百分比样本或百分比告警。原阈值和持续时间不变，历史峰值口径与新口径不可直接比较。
- 集群和 Pod 的默认健康视图展示未就绪、Pending、Failed 和 15 分钟重启次数。CrashLoopBackOff 和镜像拉取失败仅在对应等待状态出现时有样本，升级时移除这两张默认图，保留指标、告警策略和自定义视图。查询通过集群的 `e_guid` 过滤，适用时再限定命名空间、Pod、UID 和容器。无事件样本时不补零。排查无数据时还需核对 kube-state-metrics 采集状态。
- 健康告警保留原集群对象及恢复键，展示读取 `pod_context`。未登记或已删除的 Pod 可以按告警标签查看集群内历史曲线，范围受样本保留时间限制。旧告警仅展示已有标签，缺少 Pod 名时显示“未记录 Pod”。
- 当前与历史告警可传 `pod_filter`，支持 `cluster_guid`、`namespace`、`pod`、`uid`、`container` 精确匹配。服务端先筛选再统计分页。手动关闭仍使用告警 ID。
