<template>
  <!-- The sign-in pages' frame: ModeBadge's plate on testnet; around the card, the brand line and the console's address. -->
  <Teleport to="body">
    <div v-if="plate" class="console-plate" role="note" aria-label="Environment">
      <strong>{{ PLATE.mode }}</strong><span aria-hidden="true">·</span><span>{{ PLATE.note }}</span>
    </div>
  </Teleport>
  <Teleport v-if="target" :to="target">
    <p class="fiatless-brand">
      <svg width="28" height="28" viewBox="0 0 32 32" aria-hidden="true" class="flex-none">
        <g fill="#6BA6FF">
          <rect x="10" y="4" width="5" height="24" rx="1" />
          <rect x="10" y="4" width="16" height="5" rx="1" />
          <rect x="5" y="13" width="16" height="4.5" rx="1" />
        </g>
      </svg>
      <span>Fiatless</span>
      <span
        v-if="mode === 'mainnet'"
        class="inline-flex h-[22px] items-center whitespace-nowrap rounded-full border px-[9px] text-xs font-medium leading-none"
        :class="TONES.positive.pill"
        >{{ deploymentModeLabel("mainnet") }}</span
      >
    </p>
    <p class="fiatless-host"><span class="sr-only">Console address: </span>{{ host }}</p>
  </Teleport>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { TONES } from "../shared/consoleTone";
import { PLATE, deploymentModeLabel, testnetPlate, type DeploymentMode } from "../shared/deploymentMode";

// target: the column that holds the card (the page's #authentication-modal), once it is drawn.
const props = defineProps<{ mode: DeploymentMode; target: HTMLElement | null }>();
const plate = computed(() => testnetPlate({ mode: props.mode }));
const host = window.location.host;
</script>
