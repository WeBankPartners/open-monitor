<template>
  <span v-if="context" class="pod-identity" :title="context.uid">
    <strong>{{ context.pod || $t('m_pod_not_recorded') }}</strong>
    <small v-if="scope">{{ scope }}</small>
  </span>
  <span v-else :title="row.endpoint">{{ row.endpoint }}</span>
</template>

<script>
export default {
  props: {
    row: {
      type: Object,
      required: true
    }
  },
  computed: {
    context() {
      return this.row.pod_context
    },
    scope() {
      const c = this.context
      return [c.cluster_name || c.cluster_guid, c.namespace, c.container].filter(Boolean).join(' / ')
    }
  }
}
</script>

<style scoped>
.pod-identity {
  display: block;
  white-space: normal;
  overflow-wrap: anywhere;
  line-height: 1.5;
}
.pod-identity small {
  display: block;
  color: #616977;
}
</style>
