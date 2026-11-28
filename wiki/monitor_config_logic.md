# monitor-server 监控配置逻辑

这份文档描述当前代码里的配置模型，给后续用 AI 做监控配置时当事实来源。界面操作手册见 `wiki/user_guide.md`，日志解析示例见 `wiki/business_config.md`。本文以表、字段和代码路径为准。

配置时只走下面的现行模型。`business_monitor` / `business_monitor_cfg` 以及 `/alarm/business/*`、`/alarm/strategy/*`、`/alarm/grp/*` 是旧链路，路由已注释，不要再往这些表写配置。

## 1. 三块能力，三种对象

监控对外是三块能力，底层都要落到一个监控对象上。

| 能力 | 做什么 | 配置挂在哪 | 运行时产物 |
| --- | --- | --- | --- |
| 采集 | 把 exporter / 日志 / SQL 变成 Prometheus 时序 | 监控对象，业务采集再挂到业务对象上 | Prometheus 原始序列 |
| 告警 | 用指标表达式 + 阈值生成规则 | 监控组 `endpoint_group` | Prometheus rule 文件 `g_{endpointGroup}` |
| 视图 | 用指标表达式画对象视图或自定义看板 | 指标 `metric`，看板再引用指标 | monitor-server 查 Prometheus 后的图表 |

三种对象不要混：

| 概念 | 表 | 是什么 | 不是什么 |
| --- | --- | --- | --- |
| 监控对象 | `endpoint_new`（同步一份到旧表 `endpoint`） | 采集、告警、视图的技术载体。一台主机、一个进程、一个 MySQL 实例各是一条 | 不是业务系统 |
| 监控组 | `endpoint_group` | 告警策略的挂载单位。同一 `monitor_type` 的一批对象共用一套阈值 | 不是业务系统，也不是采集任务 |
| 业务对象（层级对象） | `service_group`，界面树同时写 `panel_recursive` | 系统 / 子系统。下面挂监控对象，业务日志监控、业务指标、库指标、日志关键字都挂在它上面 | 不是告警策略本身 |

关系：

```
service_group (parent 形成系统 -> 子系统)
    |-- endpoint_service_rel --> endpoint_new          这个系统下有哪些主机 / 进程 / 库
    |-- endpoint_group (service_group + monitor_type)  这个系统、这一类对象的告警挂载点
    |-- log_metric_monitor                             业务日志采集任务（日志路径）
    |-- log_keyword_monitor                            日志关键字告警任务
    |-- db_metric_monitor                              数据库 SQL 指标任务
    |-- metric (service_group)                         这个系统对外使用的指标名和 PromQL

endpoint_group
    |-- alarm_strategy --> alarm_strategy_metric / tag 阈值
    |-- notify / notify_role_rel                       通知
```

层级会向下看子节点、向上影响父节点。`fetchGlobalServiceGroupChildGuidList` 取自己和全部子孙，`fetchGlobalServiceGroupParentGuidList` 取自己和全部祖先。绑定对象、下发采集、生成告警规则都按这个范围计算。

## 2. 监控对象

### 2.1 身份

`endpoint_new` 的关键字段：

| 字段 | 含义 |
| --- | --- |
| `guid` | 主键，格式 `{name}_{ip}_{monitor_type}`。主机的 name 是 hostname |
| `monitor_type` | `host` `process` `mysql` `redis` `java` `nginx` `ping` `telnet` `http` `windows` `snmp` `pod` 等，定义在 `monitor_type` |
| `ip` | 所在主机 IP。process 与它对应的 host 必须同 IP |
| `agent_address` | 真正提供 `/metrics` 的地址。process 没有自己的 exporter，这里抄主机 node exporter 的地址 |
| `endpoint_address` | Prometheus 抓取地址。主机注册后等于 `ip:port` |
| `step` | 抓取间隔，默认 10 秒 |
| `extend_param` | 类型扩展。process 存 `process_name`、`process_tags` |
| `cluster` | 所属 Prometheus 集群，单机是 `default` |

注册入口是 `POST /monitor/agent/register`，按 `type` 分发。主机会先访问 `http://{ip}:{port}/metrics`，确认 node exporter 活着，再取 `nodename` 生成 guid：`{hostname}_{ip}_host`。

process 注册不探活。guid 为 `{name}_{ip}_process`，`address` 取同 IP 的 host 记录，然后把进程名单推到该主机 node exporter 的 `POST /process/config`。没有同 IP 的 host，process 没有采集地址。

其它类型（mysql、redis、java 等）同样是 `{name}_{ip}_{type}`，有自己的 exporter 地址。snmp、pod、自定义 exporter 也是监控对象，只是采集方式不同。

### 2.2 采集怎么进 Prometheus

monitor-server 按 `step` 把监控对象写成 Prometheus file_sd（`services/prom/file_sd.go`，`SyncSdEndpointNew`）。Prometheus 拉取 exporter 的 `/metrics`。monitor-server 不保存原始时序，视图和告警都回头查 Prometheus。

对象类型和采集器：

| 类型 | 采集器 | 原始指标从哪来 |
| --- | --- | --- |
| host | node exporter | `node_*`，以及下面的日志指标、进程指标 |
| process | 同 IP 主机上的 node exporter | `node_process_monitor_*{process_guid}` |
| mysql / redis / java | 各自 exporter，可由 agent manager 下发 | `mysql_*` / `redis_*` / `jvm_*` 等 |
| 业务日志 | 同 IP 主机上的 node exporter | `node_log_metric_monitor_value` |
| 数据库业务 SQL | db_data_exporter 一类组件 | `db_monitor_value` |
| snmp / 自定义抓取 | snmp exporter、`custom_scrape_config` | 配置的抓取目标 |

基础主机 / MySQL / Redis 指标的 PromQL 样例在 `wiki/basic_metric_doc.md`。

## 3. 指标：原始序列和 monitor 指标是两层

Prometheus 里的序列不是界面上的“指标”。界面、告警、看板用的是 `metric` 表：

| 字段 | 含义 |
| --- | --- |
| `guid` | `{metric}__{serviceGroup}`。基础指标没有 service group 时用 `{metric}__{monitor_type}` |
| `metric` | 给人看的指标名，例如 `pay_req_count` |
| `monitor_type` | 这个指标属于哪一类监控对象。业务指标是 `process` |
| `prom_expr` | 查询表达式。里面可以有 `$guid` `$address` `$ip` `$t_code` 这类占位符 |
| `service_group` | 业务指标所属层级对象。基础指标为空 |
| `workspace` | 业务指标写 `all_object`（常量 `MetricWorkspaceService`） |
| `log_metric_group` / `log_metric_config` / `db_metric_monitor` | 这条指标是哪份业务配置生成的 |

查询视图时 `ReplacePromQlKeyword` 替换占位符：`$guid` 换成当前对象 guid，`$address` 换成 agent 地址，`$t_{tag}` 换成用户选的标签值。生成告警规则时，把该监控组下全部对象的 guid / address / ip 拼成 `a|b|c`，把 `="$guid"` 换成 `=~"a|b|c"`。

所以配指标时写的是带占位符的表达式，不是某一台机器的写死 PromQL。

基础指标（CPU、内存）按 `monitor_type` 预置，对象视图的 panel / chart 按类型挂这些指标。业务指标由业务配置插入 `metric`，不手写 panel。

同环比是另一张 `metric_comparison`，从原始指标再派生一条 PromQL，配置告警时把它当成普通指标用。

## 4. 业务日志监控：这套系统的主路径

目标：一个系统关心哪些接口的访问量、成功率、耗时。配置写在业务对象上，采集发生在这个系统的主机上，查数和告警仍然走 process 监控对象。

### 4.1 为什么指标挂在 process 上

采集、告警、视图的查询入口都要求有 `monitor_type` 和监控对象。业务量不是主机指标，也没有单独的“业务 exporter 对象”，所以选定 process 作为载体：

- `log_metric_monitor.monitor_type` 一般是 `process`
- 生成的 `metric.monitor_type` 是 `process`
- 自动告警挂到 `service_{业务对象}_process` 这个监控组
- 原始序列用标签 `t_endpoint` 记下是哪个 process 产生的

process 一定关联一台 host：同 IP，且 process 的 `agent_address` 就是那台 host 的 node exporter。下发时 source 是 host，target 是 process。

### 4.2 配置分层

```
service_group
  log_metric_monitor          一条日志路径 + monitor_type（process）
    log_metric_endpoint_rel   source_endpoint=host，target_endpoint=process
    log_metric_group          用一份日志模版，在这个路径上产出一组业务指标
      log_metric_string_map   code / retcode 的值映射（成功码、服务码归一）
      metric                  每个业务指标一行，prom_expr 指向原始序列
      alarm_strategy          可选，自动挂到该业务对象的 process 监控组
      custom_dashboard        可选，自动看板
```

日志模版 `log_monitor_template` 是可复用的解析定义，不挂在某个系统上：

- `log_type`：`json`（整段 JSON）、`regular`、`custom`
- `json_regular`：从一行日志里抽出 JSON 或命名分组
- `log_param_template`：字段，例如 `code`、`retcode`、`costtime`，用 `json_key` 或 `regular` 取值
- `log_metric_template`：要产出的指标、聚合方式、标签、是否自动告警、阈值 `range_config`

一个系统引用模版时创建 `log_metric_group`，并可以加 `metric_prefix_code`。同一模版用在多个系统上时，前缀把指标名隔开。模版快照存在 `template_snapshot`，模版以后改了不会悄悄改掉已生效的配置。

标准业务指标名（模版里约定，前缀会加在前面）：

| 指标 | 含义 | PromQL 算法 |
| --- | --- | --- |
| `req_count` | 请求量 | 对原始 `agg="count"` 做 sum |
| `req_suc_count` | 成功量 | `retcode="{成功码}"` 的 count |
| `req_fail_count` | 失败量 | `retcode!="{成功码}"` 的 count |
| `req_suc_rate` / `req_fail_rate` | 成功率 / 失败率 | 成功或失败除以 `req_count`，乘 100 |
| `req_costtime_avg` | 平均耗时 | 原始 sum / count。耗时只统计成功请求 |
| `req_costtime_max` | 最大耗时 | max |

成功码来自 `log_metric_string_map` 里 `log_param_name=retcode` 且 `value_type=success` 的 `target_value`。服务码映射是 `log_param_name=code`。

`metric.guid` 形如 `pay_req_count__{serviceGroupGuid}`。

### 4.3 从日志到 Prometheus 原始序列

node exporter 提供 `POST /log_metric/config`。monitor-server 在 `SyncLogMetricExporterConfig` 里，按 **source host** 把该主机相关的全部业务配置打成 JSON 推过去。推送体里每条路径包含：

- `path`：日志文件路径，支持多文件
- `service_group`
- `target_endpoint`：匹配到的 process guid，写入原始序列的 `t_endpoint`
- `metric_group_config`：模版组的正则、参数、聚合和标签

node exporter tail 日志，在一个抓取周期（默认 10 秒）内聚合，聚合只接受 `avg` `sum` `count` `max` `min`。然后在 `/metrics` 暴露：

```
node_log_metric_monitor_value{
  key, tags, path, agg, t_endpoint, service_group, code, retcode
}
```

`key` 是带前缀的指标名。字符串值（返回码、接口名）必须先映射成标签或数值，Prometheus 只存数字。`avg` 不直接当最终值用：exporter 同时给出 `agg="sum"` 和 `agg="count"`，monitor 的 PromQL 用 sum/count 算平均。

Prometheus 只抓 host 的 node exporter。process 对象上能看到业务指标，是因为序列打了 `t_endpoint={processGuid}`，并且 `metric.prom_expr` 按 `service_group` 聚合。

### 4.4 host 和 process 怎么配对

绑定或变更业务对象下的监控对象后，`UpdateServiceConfigWithParent` 重算 endpoint rel。规则在 `UpdateLogMetricConfigAction`：

1. 取该业务对象及子孙上 `monitor_type=host` 的对象，作为 source。
2. 取 `monitor_type` 等于 `log_metric_monitor.monitor_type`（业务日志是 process）的对象，作为候选 target。
3. 已有 rel 里 target 已经不在候选集中，删掉 rel，并重新推送这台 host。
4. 这台 host 还没有 rel 时，找 guid **包含** `_{hostIp}_` 的 target。process guid 是 `{name}_{ip}_process`，所以能对上同 IP 的 process。
5. host 不再属于这个业务对象树，删掉它的 rel 并推送，相当于清空这台机器上的对应任务。

配对依赖 guid 里的 IP 片段，不读 `endpoint_new.ip` 做 join。guid 被改掉或 IP 写进别的位置，任务不会下发。

同一业务对象上要同时绑 host 和至少一条同 IP 的 process，日志任务才会落到机器上。只绑 process 或只绑 host 都不会产生 rel。

库指标的配对不同：`db_metric_monitor` 只认 `monitor_type=mysql`，source 和 target 都写成同一个 mysql 对象。

日志关键字 `log_keyword_monitor` 的配对和业务日志一样（host -> 同 IP 的目标类型），推到 node exporter 的 `POST /log_keyword/config`。关键字产生告警事件，不产生 `metric`。

### 4.5 告警和看板怎么跟着业务配置走

创建 `log_metric_group` 且 `auto_create_warn=true` 时，按模版里 `auto_alarm` 的指标，对每个服务码（再加上一个 `{code}` 兜底，匹配“其它码”）生成一条 `alarm_strategy`：

- 挂到 `endpoint_group.guid = service_{serviceGroup}_{monitorType}`，要求这个组已经存在
- `log_metric_group` 记在策略上，删除业务配置时能一起删
- 标签 `code` 用 in / notin；耗时类再把 `retcode` 限定为成功码
- 阈值、持续时间来自模版指标的 `range_config`

组还不存在时（业务对象还没绑过 process），自动告警会跳过挂载。先绑对象，再开自动告警。

`auto_create_dashboard=true` 时按同样的指标生成 `custom_dashboard` 和图表序列，PromQL 用上面的 `metric.prom_expr`。

策略写入后 `SyncPrometheusRuleFile`：

- 组的 `service_group` 为空：成员来自 `endpoint_group_rel`
- 组的 `service_group` 非空：成员是该节点及子孙在 `endpoint_service_rel` 里、且 `monitor_type` 与组一致的对象。业务监控组不靠 `endpoint_group_rel` 维护成员
- 表达式里的 `$guid` / `$address` / `$ip` 换成这些成员。业务指标的表达式按 `service_group` 过滤，通常没有 `$guid`
- 规则文件名 `g_{endpointGroupGuid}`，按对象所在 cluster 下发

有一条保护：最近 60 秒内某个 `*_req_count` 的 `code` 基数超过阈值时，对应 `log_metric_group.status` 会被打成 `disabled`，并不再下发到 node exporter。服务码映射配得太宽，会把接口维度打爆。

### 4.6 数据库业务指标

`db_metric_monitor` 同样挂在 `service_group`，字段是 `metric_sql`、`metric`、`monitor_type`（固定按 mysql 去配对）。生成的 `metric.prom_expr` 是：

```
db_monitor_value{key="{metric}",service_group="{serviceGroup}"}
```

它不走 node exporter 日志尾追，由 DB 采集组件执行 SQL。告警组是 `service_{serviceGroup}_mysql`。

## 5. 监控组与告警

手工告警也是同一套表，不限于业务指标。

`alarm_strategy` 必填 `endpoint_group`。一条策略下可以有多条 `alarm_strategy_metric`（与条件），每条再挂 `alarm_strategy_tag` / `alarm_strategy_tag_value`。通知是 `notify`（`alarm_action` 为 `firing` 或 `ok`）加 `notify_role_rel`。

业务对象自动生成的组 guid 固定为 `service_{serviceGroupGuid}_{monitorType}`，在 `getCreateEndpointGroupByServiceAction` 里创建：给业务对象新绑上一种 `monitor_type`，就补这个组，并沿祖先各补一份。组的成员随 `endpoint_service_rel` 变化，绑对象之后会对该组 `SyncPrometheusRuleFile`。

不挂业务对象的组（例如 `default_host_group`、`default_process_group`）用 `endpoint_group_rel` 存成员，注册对象时按类型加入默认组。给这种组配阈值，对组内每个对象生效。

告警事件从 Prometheus webhook `POST /monitor/webhook` 进来，用 `strategy_guid` 找回策略。`process_guid` 标签能把事件归到 process 对象。

对象上的 `alarm_enable=0` 表示该对象不参与告警。

## 6. 视图

两类视图都只消费 `metric`，不直接读采集配置。

对象视图按 `monitor_type` 组织：`panel` 是 Tab 分组，`chart` 挂一组指标。查某个对象时，用该对象替换表达式里的 `$guid` / `$address`。业务指标的 `monitor_type` 是 process，所以出现在 process 对象视图里，不出现在 host 视图里。

自定义看板 `custom_dashboard` / `custom_chart` / `custom_chart_series` 可以跨对象。业务配置自动生成的看板，序列上的 `metric` 和 `prom_expr` 指向该 `log_metric_group` 的指标。标签过滤走 `$t_code`、`$t_retcode`。

层级对象本身也能开一张系统视图：`MatchServicePanel` 按该对象关联的 endpoint 把基础图和业务图拼在一起。这是“看这个系统下有什么”，不是另一套指标。

## 7. 配一条业务监控的顺序

下面每一步都依赖前一步。AI 改配置时按这个顺序检查，缺哪一步补哪一步，不要跳过配对。

1. 注册 host。确认 node exporter 可访问，guid 为 `{hostname}_{ip}_host`，`agent_address` 是 `ip:port`。
2. 注册 process。同 IP，guid 为 `{进程名}_{ip}_process`，`extend_param.process_name` 是主机上真实进程名。注册动作会把进程名单推到这台 node exporter。
3. 创建业务对象。`service_group.guid` 与 `panel_recursive.guid` 相同，`parent` 指向父系统；子系统的对象和配置会被父节点看见。
4. 把 host 和 process（以及需要的 mysql）写入该业务对象的 `endpoint_service_rel`。这一步会创建 `service_{guid}_host`、`service_{guid}_process` 等监控组，并重算日志 / 关键字 / DB 的 endpoint rel。
5. 准备或复用 `log_monitor_template`：日志样例、正则、`code` / `retcode` / 耗时字段、要产出的指标和聚合。
6. 在该业务对象上建 `log_metric_monitor`：`log_path` 是目标主机上的日志路径，`monitor_type=process`。
7. 建 `log_metric_group`：引用模版，填 `metric_prefix_code`、服务码映射、成功返回码。需要告警和看板时打开 `auto_create_warn`、`auto_create_dashboard`。此时 process 监控组必须已经存在。
8. 确认 `log_metric_endpoint_rel` 出现 source=host、target=同 IP process，并且 node exporter 的 `/log_metric/config` 已收到这份路径。
9. 等一个抓取周期后，Prometheus 里应有 `node_log_metric_monitor_value{service_group="...",key="{prefix}_req_count",t_endpoint="{processGuid}"}`。
10. `metric` 表有 `{prefix}_req_count__{serviceGroup}` 等行。视图查的是这些 PromQL，不是原始序列本身。
11. 告警看 `endpoint_group=service_{serviceGroup}_process` 下的 `alarm_strategy`，以及 Prometheus 规则文件 `g_service_{serviceGroup}_process`。

改绑定、改路径、改指标组、禁用指标组，都会重新推送受影响 host 的 node exporter 配置。只改 `metric.prom_expr` 不会改变采集，只改变查询和告警怎么解释已经采上来的数。

## 8. 配置时必须守住的约束

- 业务日志、关键字、库指标的归属是 `service_group`，不是某台主机，也不是监控组。
- 业务指标的 `monitor_type` 用 `process`。不要把业务 PromQL 配到 host 类型上，对象视图和默认告警组会对不上。
- 下发目标是 host 的 node exporter。process 只提供 guid 和同 IP 这层关联。
- 配对键是 guid 中的 `_{ip}_`。注册时让系统按 `{name}_{ip}_{type}` 生成 guid。
- 一个 `log_metric_monitor` 的 `monitor_type` 决定 target 类型。改成别的类型后，target 会按新类型重配，旧 process rel 会被删掉。
- 指标 guid 在一个 service group 内必须唯一。同一前缀重复创建会报 `Metric duplicate`。
- 自动告警依赖监控组先存在，监控组在第一次绑上对应类型的对象时创建。
- 挂在业务对象上的监控组，成员来自 `endpoint_service_rel`（含子孙），不是 `endpoint_group_rel`。给这种组“加减成员”要改业务对象的对象绑定。
- `log_metric_group.status=disabled` 的组不会下发到 node exporter。
- 服务码不要不做映射就直接当 `code` 标签。基数过大会触发自动关闭。
- 表达式占位符只在查询和规则生成时替换。写进 `metric.prom_expr` 的应该保留 `$t_code` 这类占位符。
- 删除业务对象会级联删除它的日志监控、库指标、关键字、指标和自动告警，并让父节点重算采集和下发规则。

## 9. 现行接口

前缀是 `/monitor`。业务配置以 v2 为准。

| 目的 | 方法与路径 |
| --- | --- |
| 注册 / 注销对象 | `POST /agent/register`，`POST /agent/deregister` |
| 查对象 | `GET /monitor/endpoint/query`，`GET /monitor/endpoint/get/:guid` |
| 层级对象 | `/alarm/org/panel` 及 `/alarm/org/endpoint` |
| 业务对象下某类对象 | `GET /service/service_group/:serviceGroup/endpoint/:monitorType` |
| host 与 process 的可配对关系 | `GET /service/service_group/endpoint_rel?serviceGroup&sourceType&targetType` |
| 日志路径 | `/service/log_metric/log_metric_monitor` |
| 模版 | `/service/log_metric/log_monitor_template` |
| 按模版建指标组 | `/service/log_metric/log_metric_group` |
| 自定义指标组 | `/service/log_metric/custom/log_metric_group` |
| 启用 / 禁用指标组 | `PUT /service/log_metric/log_metric_group/status` |
| 库指标 | `/service/db_metric` |
| 日志关键字 | `/service/log_keyword/*` |
| 库关键字 | `/service/db_keyword/*` |
| 监控组与成员、通知 | `/alarm/endpoint_group` |
| 告警策略 | `/alarm/strategy` |
| 指标 | `/dashboard/new/metric`，`/monitor/metric/list` |
| 对象视图图表 | `/dashboard/new/panel`，`/dashboard/new/chart` |
| 自定义看板 | `/dashboard/custom`，`/chart/custom` |

对象绑定走 `/alarm/org/endpoint/update`。它同时写 `panel_recursive.endpoint` 和 `endpoint_service_rel`，并触发采集重算和规则重下发。不要只插其中一张表。
