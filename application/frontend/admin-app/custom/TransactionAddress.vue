<template>
  <component
    :is="identity.kind === 'ours' ? 'a' : 'span'"
    :href="identity.kind === 'ours' ? walletHref : undefined"
    :title="identity.full || undefined"
    class="flex min-w-0 items-center gap-1.5 font-mono text-xs leading-none"
    :class="
      identity.kind === 'ours'
        ? 'text-consoleLink hover:underline text-consoleLink'
        : 'text-consoleTextDim text-consoleTextDim'
    "
  >
    <!-- The marker, not its colour, carries the meaning; ours is the chain's logo. -->
    <img
      v-if="identity.kind === 'ours' && chainLogo"
      :src="chainLogo"
      class="h-4 w-4 shrink-0 object-contain"
      alt="A wallet on this deployment"
    />
    <svg
      v-else-if="identity.kind === 'ours'"
      viewBox="0 0 24 24"
      class="h-4 w-4 shrink-0 text-consoleLink"
      fill="none"
      stroke="currentColor"
      stroke-width="1.8"
      role="img"
      aria-label="A wallet on this deployment"
    >
      <path d="M3 8.5A2.5 2.5 0 0 1 5.5 6H18a3 3 0 0 1 3 3v6a3 3 0 0 1-3 3H5.5A2.5 2.5 0 0 1 3 15.5Z" />
      <path d="M3 8.5V8a2 2 0 0 1 2-2h10" stroke-linecap="round" />
      <circle cx="16.5" cy="12" r="1.3" fill="currentColor" stroke="none" />
    </svg>
    <!-- A globe, not an arrow: the cell is not a link and an arrow promises one. -->
    <svg
      v-else-if="identity.kind === 'external'"
      viewBox="0 0 24 24"
      class="h-4 w-4 shrink-0 text-consoleTextDim"
      fill="none"
      stroke="currentColor"
      stroke-width="1.8"
      role="img"
      aria-label="An address outside this deployment"
    >
      <circle cx="12" cy="12" r="9" />
      <path d="M3 12h18" stroke-linecap="round" />
      <path d="M12 3c2.4 2.6 3.7 5.6 3.7 9S14.4 18.4 12 21C9.6 18.4 8.3 15.4 8.3 12S9.6 5.6 12 3Z" />
    </svg>
    <!-- Either no address in this column (a UTXO spend has no single sender) or unresolved ownership; the label says which. -->
    <svg
      v-else
      viewBox="0 0 24 24"
      class="h-4 w-4 shrink-0 text-consoleTextDim"
      fill="none"
      stroke="currentColor"
      stroke-width="1.8"
      stroke-dasharray="3 2.6"
      role="img"
      :aria-label="
        identity.full
          ? 'Ownership of this address is unknown'
          : 'No address is recorded on this side'
      "
    >
      <circle cx="12" cy="12" r="9" />
    </svg>
    <span v-if="identity.short" class="truncate leading-none">{{ identity.short }}</span>
    <span v-else class="truncate font-sans leading-none">Not recorded</span>
  </component>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { CHAIN_LOGO_ANNOTATION, addressIdentity } from "./addressDisplay";
import { chainLogoSrc } from "./chainLogo";
import { CONSOLE_BASE_URL } from "./consoleUrl";

// External addresses are not links: explorer_url is a transaction template, so there is no address page to trust.
const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const identity = computed(() => addressIdentity(props.record, props.column.name));
const chainLogo = computed(() => chainLogoSrc(props.record[CHAIN_LOGO_ANNOTATION]));

const walletHref = computed(() =>
  identity.value.walletId
    ? `${CONSOLE_BASE_URL}/resource/wallets/show/${encodeURIComponent(identity.value.walletId)}`
    : undefined,
);
</script>
