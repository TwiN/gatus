<template>
  <div :class="depth === 0 ? 'endpoint-group border rounded-lg overflow-hidden' : 'endpoint-group border rounded-lg overflow-hidden mt-4'">
    <div
      @click="$emit('toggle', node.path)"
      class="endpoint-group-header flex items-center justify-between p-4 bg-card border-b cursor-pointer hover:bg-accent/50 transition-colors"
    >
      <div class="flex items-center gap-3">
        <ChevronDown v-if="uncollapsedGroups.has(node.path)" class="h-5 w-5 text-muted-foreground" />
        <ChevronUp v-else class="h-5 w-5 text-muted-foreground" />
        <h2 :class="depth === 0 ? 'text-xl font-semibold text-foreground' : 'text-lg font-semibold text-foreground'">{{ node.name }}</h2>
      </div>
      <div class="flex items-center gap-2">
        <span v-if="node.failingCount > 0" class="bg-red-600 text-white px-2 py-1 rounded-full text-sm font-medium">
          {{ node.failingCount }}
        </span>
        <CheckCircle v-else class="h-6 w-6 text-green-600" />
      </div>
    </div>
    <div v-if="uncollapsedGroups.has(node.path)" class="endpoint-group-content p-4">
      <div v-if="node.suites.length > 0" class="mb-4">
        <h3 class="text-sm font-semibold text-muted-foreground uppercase tracking-wider mb-3">Suites</h3>
        <div class="grid gap-3 grid-cols-1 sm:grid-cols-2 lg:grid-cols-3">
          <SuiteCard
            v-for="suite in node.suites"
            :key="suite.key"
            :suite="suite"
            :maxResults="maxResults"
            @showTooltip="(...args) => $emit('showTooltip', ...args)"
          />
        </div>
      </div>
      <div v-if="node.endpoints.length > 0">
        <h3 v-if="node.suites.length > 0" class="text-sm font-semibold text-muted-foreground uppercase tracking-wider mb-3">Endpoints</h3>
        <div class="grid gap-3 grid-cols-1 sm:grid-cols-2 lg:grid-cols-3">
          <EndpointCard
            v-for="endpoint in node.endpoints"
            :key="endpoint.key"
            :endpoint="endpoint"
            :maxResults="maxResults"
            :showAverageResponseTime="showAverageResponseTime"
            @showTooltip="(...args) => $emit('showTooltip', ...args)"
          />
        </div>
      </div>
      <GroupNode
        v-for="child in node.children"
        :key="child.path"
        :node="child"
        :depth="depth + 1"
        :uncollapsedGroups="uncollapsedGroups"
        :maxResults="maxResults"
        :showAverageResponseTime="showAverageResponseTime"
        @toggle="(path) => $emit('toggle', path)"
        @showTooltip="(...args) => $emit('showTooltip', ...args)"
      />
    </div>
  </div>
</template>

<script setup>
import { ChevronDown, ChevronUp, CheckCircle } from 'lucide-vue-next'
import EndpointCard from '@/components/EndpointCard.vue'
import SuiteCard from '@/components/SuiteCard.vue'

defineOptions({ name: 'GroupNode' })

defineProps({
  node: { type: Object, required: true },
  depth: { type: Number, default: 0 },
  uncollapsedGroups: { type: Set, required: true },
  maxResults: { type: Number, required: true },
  showAverageResponseTime: { type: Boolean, default: true }
})

defineEmits(['toggle', 'showTooltip'])
</script>
