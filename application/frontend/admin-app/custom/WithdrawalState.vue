<template>
  <div class="min-w-0">
    <span
      class="inline-flex h-[22px] items-center gap-1.5 whitespace-nowrap rounded-full border px-[9px] text-xs font-semibold"
      :class="view.pill"
    >
      <span class="h-[5px] w-[5px] shrink-0 rounded-full" :class="view.dot" aria-hidden="true"></span>
      {{ record.status === 'confirmed' ? 'Confirmed' : view.label }}
    </span>
    <!-- The list has dedicated proof and reason columns. The record keeps
         those explanations together with its status. -->
    <p v-if="detailed" class="mt-1 text-xs text-consoleTextDim">{{ view.chainProof }}</p>
    <!-- The list gets the finding in one clause and the record page gets the
         instruction. The full sentence in a 130px list column wrapped to six
         lines and turned a six-row payout queue into a page of prose. -->
    <p
      v-if="detailed && view.why"
      class="mt-0.5 max-w-[52ch] text-xs leading-[1.45] text-consoleTextFaint"
    >{{ view.why }}</p>
    <p
      v-else-if="detailed && view.shortWhy"
      class="mt-0.5 text-xs text-consoleTextFaint"
      :title="view.why"
    >{{ view.shortWhy }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { withdrawalView } from "./withdrawalState";

// Compact status on the list; the detailed record also carries its evidence.
const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const view = computed(() => withdrawalView(props.record));
// The record page has room for the whole sentence; a list row does not.
const detailed = computed(() => (props.meta as { detailed?: boolean } | undefined)?.detailed === true);
</script>
