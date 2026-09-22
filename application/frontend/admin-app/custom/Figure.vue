<template>
  <div class="console-figure text-[13px]" :title="amount.exact">
    <span class="text-consoleText"
      >{{ amount.text
      }}<!-- A cut figure is marked by its own amber ellipsis. --><span
        v-if="amount.truncated"
        class="text-consoleWarning"
        aria-hidden="true"
      >…</span></span>
    <!-- No asset symbol: the console's role cannot read chain_assets, and guessing it from the chain is wrong for tokens. -->
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { formatAssetAmount } from "./exactDecimal";

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const amount = computed(() => formatAssetAmount(props.record[props.column.name]));
</script>
