<template>
  <span class="inline-flex items-center gap-1.5 whitespace-nowrap text-xs">
    <span class="text-consoleTextFaint">{{ credit ? 'from' : 'to' }}</span>
    <span v-if="!visible" class="text-consoleTextFaint">Withheld</span>
    <template v-else>
      <a v-if="identity.walletId" :href="walletHref" :title="identity.full" class="font-mono text-consoleLink hover:underline" @click.stop>{{ identity.short }}</a>
      <span v-else :title="identity.full || undefined" :class="identity.full ? 'font-mono text-consoleTextDim' : 'text-consoleTextDim'">{{ identity.short || missingAddress }}</span>
      <span v-if="identity.kind === 'ours'" class="rounded border border-consoleLine px-1 text-[10px] text-consoleTextDim">Ours</span>
      <span v-else-if="identity.kind === 'external'" class="text-consoleTextFaint">external</span>
      <span v-else-if="identity.full" class="text-consoleTextFaint">ownership unknown</span>
    </template>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { addressIdentity } from "./addressDisplay";
import { isPositiveExactDecimal } from "./exactDecimal";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { can } from "./can";

const props = defineProps<{ record: Record<string, unknown>; adminUser?: unknown }>();
const credit = computed(() => isPositiveExactDecimal(props.record.wallet_amount));
const field = computed(() => credit.value ? "sender_address" : "recipient_address");
const visible = computed(() => can(props.adminUser, `field:wallet_transactions.${field.value}`));
const identity = computed(() => addressIdentity(props.record, field.value));
const walletHref = computed(() => `${CONSOLE_BASE_URL}/resource/wallets/show/${encodeURIComponent(identity.value.walletId ?? "")}`);
const missingAddress = computed(() => credit.value && props.record._chain_code === "bitcoin" ? "Multiple inputs" : "Not recorded");
</script>
