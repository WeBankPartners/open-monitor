<template>
  <Modal v-model="visible" :title="`${$t('m_business_code_view')} · ${name}`" :width="820"
         :mask-closable="false" :closable="!cleaning"
  >
    <div class="code-filters">
      <Select v-if="metricKeys.length" v-model="metric" style="width: 240px" :disabled="busy" @on-change="load">
        <Option v-for="key in metricKeys" :key="key" :value="key">{{ key }}</Option>
      </Select>
      <Select v-model="days" style="width: 215px" :disabled="busy" @on-change="load">
        <Option v-for="value in [3, 7]" :key="value" :value="value">{{ $t('m_business_code_days', {days: value}) }}</Option>
      </Select>
      <Input v-model.trim="search" clearable :placeholder="$t('m_business_code_search')" style="width: 200px" />
      <Button icon="md-refresh" :disabled="busy" @click="load">{{ $t('m_business_code_refresh') }}</Button>
    </div>
    <Alert v-if="error" type="error">{{ error }}</Alert>
    <template v-if="preview && preview.metric">
      <p>{{ $t('m_business_code_summary', {current: preview.current_count, total: preview.rows.length, days: preview.history_days, expired: preview.expired_count}) }}</p>
      <p v-if="preview.guard_codes" :class="{'over-limit': preview.guard_codes.length > preview.threshold}">
        {{ $t('m_business_code_guard', {count: preview.guard_codes.length, threshold: preview.threshold}) }}
      </p>
      <RadioGroup v-if="preview.guard_codes" v-model="scope" class="code-scopes">
        <Radio label="configuration">{{ $t('m_business_code_scope_configuration') }}</Radio>
        <Radio label="guard">{{ $t('m_business_code_scope_guard') }}</Radio>
      </RadioGroup>
    </template>
    <Table size="small" :max-height="410" :columns="columns" :data="pageRows" :loading="loading || cleaning" />
    <Page v-if="filteredRows.length > pageSize" :current="page" :page-size="pageSize" :total="filteredRows.length"
          size="small" class="code-pagination" @on-change="page = $event"
    />
    <p v-if="preview && preview.expired_count && !preview.cleanup_enabled" class="cleanup-hint">
      {{ $t('m_business_code_cleanup_disabled') }}
    </p>
    <div slot="footer">
      <Button :disabled="cleaning" @click="visible = false">{{ $t('m_close') }}</Button>
      <Button type="error" :loading="cleaning" :disabled="!canClean" @click="confirmCleanup">
        {{ $t('m_business_code_cleanup') }}
      </Button>
    </div>
  </Modal>
</template>

<script>
import httpRequest from '@/assets/js/axiosHttp'

export const custom_api_enum = [
  {businessLogCodeLabels: 'get'},
  {businessLogCodeLabels: 'post'},
]

export default {
  data() {
    return {
      visible: false,
      loading: false,
      cleaning: false,
      requestId: 0,
      group: '',
      name: '',
      days: 3,
      metric: '',
      metricKeys: [],
      scope: 'configuration',
      search: '',
      page: 1,
      pageSize: 20,
      error: '',
      preview: null,
    }
  },
  computed: {
    busy() {
      return this.loading || this.cleaning
    },
    canClean() {
      return !this.busy && this.scope === 'configuration' && this.preview && this.preview.cleanup_enabled && this.preview.expired_count > 0
    },
    columns() {
      return [
        {
          title: 'code',
          key: 'code',
          tooltip: true
        },
        {
          title: this.$t('m_business_code_state'),
          width: 245,
          render: (h, {row}) => h('span', this.$t(row.expired ? 'm_business_code_expired' : row.current ? 'm_business_code_current' : 'm_business_code_retained')),
        },
      ]
    },
    filteredRows() {
      const search = this.search.toLowerCase()
      if (!this.preview) {
        return []
      }
      const rows = this.scope === 'guard' && this.preview.guard_codes
        ? this.preview.guard_codes.map(code => ({
          code,
          current: true
        })) : this.preview.rows
      return rows.filter(row => row.code.toLowerCase().includes(search))
    },
    pageRows() {
      const start = (this.page - 1) * this.pageSize
      return this.filteredRows.slice(start, start + this.pageSize)
    },
  },
  watch: {
    search() {
      this.page = 1
    },
    scope() {
      this.page = 1
    },
  },
  methods: {
    open(row) {
      this.group = row.guid
      this.name = row.name
      this.days = 3
      this.metric = ''
      this.metricKeys = []
      this.scope = 'configuration'
      this.search = ''
      this.visible = true
      this.load()
    },
    async requestCodes(method, payload) {
      const response = await httpRequest({
        method,
        url: this.$root.apiCenter.businessLogCodeLabels,
        timeout: 65000,
        params: method === 'GET' ? payload : undefined,
        data: method === 'POST' ? payload : undefined,
      })
      const body = window.request ? response : response.data
      if (body.status !== 'OK') {
        throw new Error(body.message)
      }
      return body.data
    },
    async load() {
      const id = ++this.requestId
      this.loading = true
      this.error = ''
      this.preview = null
      this.page = 1
      try {
        const result = await this.requestCodes('GET', {
          group: this.group,
          metric: this.metric,
          days: this.days
        })
        if (id === this.requestId) {
          this.metricKeys = result.metric_keys
          this.metric = result.metric
          this.preview = result
          if (!result.guard_codes) {
            this.scope = 'configuration'
          }
        }
      } catch (error) {
        if (id === this.requestId) {
          this.showError(error)
        }
      } finally {
        if (id === this.requestId) {
          this.loading = false
        }
      }
    },
    showError(error) {
      const response = error.response
      this.error = (response && response.data && response.data.message) || error.message
    },
    confirmCleanup() {
      if (this.canClean) {
        this.$Modal.confirm({
          title: this.$t('m_business_code_cleanup'),
          content: this.$t('m_business_code_cleanup_confirm', {
            count: this.preview.expired_count,
            days: this.days
          }),
          onOk: () => this.cleanup(),
        })
      }
    },
    async cleanup() {
      if (!this.canClean) {
        return
      }
      const payload = {
        group: this.group,
        metric: this.metric,
        days: this.days,
        preview_token: this.preview.preview_token
      }
      this.cleaning = true
      this.error = ''
      try {
        const result = await this.requestCodes('POST', payload)
        this.$Message.success(this.$t('m_business_code_cleanup_done', {count: result.deleted_codes}))
        await this.load()
      } catch (error) {
        this.preview = null
        this.showError(error)
      } finally {
        this.cleaning = false
      }
    },
  },
}
</script>

<style scoped>
.code-filters {
  display: flex;
  gap: 8px;
  margin-bottom: 12px;
}
.code-pagination,
.cleanup-hint {
  margin-top: 12px;
}
.code-scopes {
  margin-bottom: 8px;
}
.over-limit {
  color: #ed4014;
}
</style>
