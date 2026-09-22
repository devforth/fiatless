<template>
  <div>
    <span v-if="stale" title="Scanner stale" class="inline-flex h-[22px] items-center gap-1.5 whitespace-nowrap rounded-full border border-pillWarningEdge bg-pillWarningFill px-[9px] text-xs font-semibold text-consoleWarning">
      <span class="h-[5px] w-[5px] rounded-full bg-consoleWarning" aria-hidden="true"></span>Stalled
    </span>
    <TransactionState v-else :record="record" :column="column" :resource="resource" />
    <p v-if="stale && networkHref" class="mt-1 text-xs"><a :href="networkHref" class="text-consoleLink hover:underline" @click.stop>open network</a></p>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { AdminForthResourceColumnCommon, AdminForthResourceCommon } from "@/types/Common";
import TransactionState from "./TransactionState.vue";
import { foreignKeyOf } from "./addressDisplay";
import { useCoreStore } from "@/stores/core";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { can } from "./can";

const props = defineProps<{ column: AdminForthResourceColumnCommon; record: Record<string, unknown>; resource: AdminForthResourceCommon }>();
const stale = computed(() => (props.record.scanner_stale === true || props.record.scanner_stale === "true") && ["detected", "confirming"].includes(String(props.record.state)));
const core = useCoreStore();
// Merchant pages reuse this cell, and a merchant cannot open a network.
const networkHref = computed(() => {
  const id = foreignKeyOf(props.record, "blockchain_id");
  return id && can(core.adminUser, "blockchains:show") ? `${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(id)}` : "";
});
</script>
