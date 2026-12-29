// The cluster endpoint owns kube-state-metrics alerts, even when the Pod
// never started. Use its labels to drill down without requiring an agent.
export function alarmTarget(row) {
  const c = row.pod_context
  if (!c) {
    const guid = row.endpoint_guid || row.endpoint
    if (!guid) {
      return null
    }
    return {
      option_name: row.endpoint,
      option_value: guid,
      type: guid.split('_').pop()
    }
  }
  const cluster = (row.endpoint_guid || row.endpoint) === c.cluster_guid || !c.pod_endpoint_guid
  const guid = cluster ? c.cluster_guid : c.pod_endpoint_guid
  if (!guid || !c.pod) {
    return null
  }
  return {
    option_name: guid,
    option_value: guid,
    type: cluster ? 'k8s' : 'pod',
    podContext: c,
    alarmStart: row.start,
    alarmEnd: row.status === 'ok' ? row.end : null
  }
}

export function podTags(context) {
  return ['namespace', 'pod', 'uid', 'container']
    .filter(key => context[key])
    .map(key => ({
      tagName: key,
      equal: 'in',
      tagValue: [context[key]]
    }))
}

// Kubernetes options keep their opaque GUID for queries and navigation.
export function endpointLabel(option) {
  if (!option) {
    return ''
  }
  if ((option.type === 'pod' || option.type === 'k8s') && option.option_name) {
    return option.option_name
  }
  return option.option_text || option.option_value
}
