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
    <!-- The marker, not the colour, is what carries the meaning: colour alone
         would say nothing to an operator who cannot separate these two hues.
         Ours is the chain's own logo, so the row also says which chain. -->
    <img
      v-if="identity.kind === 'ours' && chainLogo"
      :src="chainLogo"
      class="h-4 w-4 shrink-0 object-contain"
      alt="A wallet on this deployment"
    />
    <!-- A wallet, for a chain whose catalog row carries no logo. The marker
         must not vanish just because an image is missing. -->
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
    <!-- A globe, not an outbound arrow: the cell is deliberately not a link,
         and the arrow glyph promises one. Drawn bare like the logo beside it,
         so the two markers sit on the same visual footing. -->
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
    <!-- Two different rows land here: one that carries no address at all in
         this column (a UTXO spend has no single sender), and one whose
         ownership the list hook could not resolve. The marker said neither,
         and at 1.94:1 it could not be read anyway -- so the state an operator
         most needs to see before treating a row as a payout was the one state
         the cell did not show. It carries the sibling markers' grey now, the
         label names which of the two states it is, and a row with no address
         prints a word rather than a dash that reads as missing data. -->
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

// One counterparty address on the Transactions list: short, marked as ours or
// external, and a link to the wallet only when it is ours. An external address
// is deliberately inert -- the catalog's explorer_url is a transaction
// template (/tx/{{tx_id}}), so there is no address page to send anyone to, and
// a link that guesses one would be a link to the wrong thing.
const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const identity = computed(() => addressIdentity(props.record, props.column.name));
// The family's own logo ("/static/trx.svg"), proxied same-origin by
// chainLogoSrc. Empty when the row carried none, and the lettered badge
// takes over -- the marker must not vanish just because an image is missing.
const chainLogo = computed(() => chainLogoSrc(props.record[CHAIN_LOGO_ANNOTATION]));

const walletHref = computed(() =>
  identity.value.walletId
    ? `${CONSOLE_BASE_URL}/resource/wallets/show/${encodeURIComponent(identity.value.walletId)}`
    : undefined,
);
</script>
