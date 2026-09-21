<template>
  <div class="flex min-w-0 items-center gap-3">
    <img
      v-if="logoUrl"
      :src="logoUrl"
      :alt="`${name} logo`"
      class="h-8 w-8 shrink-0 object-contain"
    />
    <div
      v-else
      class="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-consoleRaised text-sm font-semibold text-consoleTextDim ring-1 ring-consoleLine bg-consoleSurface text-consoleText"
      aria-hidden="true"
    >
      {{ fallbackInitial }}
    </div>
    <div class="min-w-0">
      <div class="truncate font-medium text-consoleText">
        {{ name }}
        <span v-if="symbol" class="font-normal text-consoleTextDim">
          ({{ symbol }})
        </span>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { chainLogoSrc } from "./chainLogo";

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, any>;
  meta: any;
  resource: AdminForthResourceCommon;
  adminUser: AdminUser;
}>();

const name = computed(() => props.record.name || props.record.code || "-");
const symbol = computed(() => props.record.symbol || "");
const logoUrl = computed(() => chainLogoSrc(props.record.logo_url));
const fallbackInitial = computed(() => String(name.value).charAt(0).toUpperCase() || "?");
</script>
