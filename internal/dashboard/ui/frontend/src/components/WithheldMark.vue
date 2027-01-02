<script setup lang="ts">
import { computed } from 'vue'
import type { WithheldPods } from '../lib/api'
import { withheldReasons } from '../lib/risk'

const props = defineProps<{ withheld?: WithheldPods }>()
const reasons = computed(() => withheldReasons(props.withheld))
</script>

<template>
  <span
    v-for="r in reasons"
    :key="r.reason"
    class="badge badge-dim"
    data-test="withheld"
    :title="`${r.pods} pod(s) wait: ${r.detail}`"
    >{{ r.label }}</span
  >
</template>
