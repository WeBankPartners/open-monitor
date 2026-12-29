<template>
  <div class="portal-search">
    <ul class="search-ul">
      <li class="search-li">
        <Select
          style="width:400px;"
          v-model="endpoint"
          :title="endpointLabel(endpointObject)"
          filterable
          clearable
          remote
          ref="select"
          :placeholder="$t('m_requestMoreData')"
          @on-open-change="getEndpointList('.')"
          @on-query-change="debounceGetEndpointList"
        >
          <Option v-for="(option, index) in endpointList" :value="option.option_value" :label="endpointLabel(option)" :key="option.option_value">
            <TagShow :list="endpointList" name="option_type_name" :tagName="option.option_type_name" :index="index"></TagShow>
            <span :title="endpointLabel(option)">{{ endpointLabel(option) }}</span>
          </Option>
          <Option value="moreTips" disabled>{{$t('m_tips_requestMoreData')}}</Option>
        </Select>
      </li>
      <li class="search-li">
        <Button type="primary" @click="routerChange">{{$t('m_button_search')}}</Button>
      </li>
    </ul>
  </div>
</template>

<script>
import {endpointLabel} from '@/assets/js/pod'
import {debounce} from 'lodash'
import TagShow from '@/components/Tag-show.vue'
export default {
  name: '',
  data() {
    return {
      endpoint: '',
      endpointObject: {},
      endpointList: [],
      request: this.$root.$httpRequestEntrance.httpRequestEntrance,
      apiCenter: this.$root.apiCenter,
    }
  },
  watch: {
    endpoint(val) {
      if (val) {
        this.endpointObject = this.endpointList.find(ep => ep.option_value === val)
      } else {
        this.endpointObject = {}
      }
    },
  },
  mounted() {
    this.getEndpointList()
  },
  methods: {
    endpointLabel,
    debounceGetEndpointList: debounce(function (tempQuery) {
      if (tempQuery && tempQuery === endpointLabel(this.endpointObject)) {
        return
      }
      const query = tempQuery ? tempQuery : '.'
      this.getEndpointList(query)
    }, 500),
    getEndpointList(query='.') {
      const params = {
        search: query,
        page: 1,
        size: 1000
      }
      this.request('GET', this.apiCenter.resourceSearch.api, params, responseData => {
        this.endpointList = responseData
      })
    },
    routerChange(){
      if (!this.endpointObject) {
        return
      }
      this.$router.push({
        name: 'endpointView',
        params: this.endpointObject
      })
    },
  },
  components: {
    TagShow
  }
}
</script>

<style scoped lang="less">
.portal-search {
  padding-top:15%;
  width: 512px;
  margin: 0 auto;
}
.search-li {
  display: inline-block;
}
.search-ul>li:not(:first-child) {
  padding-left: 12px;
}
</style>
