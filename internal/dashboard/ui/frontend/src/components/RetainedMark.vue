<script setup lang="ts">
import { timeAgo } from '../lib/format'

// since is when the resource was first kept for lack of data; the mark shows
// nothing for a resource the last pass computed.
defineProps<{ since?: string }>()
</script>

<template>
  <span
    v-if="since"
    class="badge badge-dim"
    data-test="retained"
    :title="`No data since ${since}: the last computed value is kept`"
  >
    kept, no data since {{ timeAgo(since) }}
  </span>
</template>
