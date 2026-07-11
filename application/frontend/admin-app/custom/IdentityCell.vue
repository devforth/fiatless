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
      class="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-gray-100 text-sm font-semibold text-gray-700 ring-1 ring-gray-200 dark:bg-gray-800 dark:text-gray-200 dark:ring-gray-700"
      aria-hidden="true"
    >
      {{ fallbackInitial }}
    </div>
    <div class="min-w-0">
      <div class="truncate font-medium text-gray-900 dark:text-gray-100">
        {{ name }}
        <span v-if="symbol" class="font-normal text-gray-500 dark:text-gray-400">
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

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, any>;
  meta: any;
  resource: AdminForthResourceCommon;
  adminUser: AdminUser;
}>();

const name = computed(() => props.record.name || props.record.code || "-");
const symbol = computed(() => props.record.symbol || "");
const logoUrl = computed(() => {
  const rawUrl = props.record.logo_url;
  if (!rawUrl) {
    return "";
  }
  if (/^(https?:)?\/\//i.test(rawUrl) || /^(data|blob):/i.test(rawUrl)) {
    return rawUrl;
  }

  const fiatlessBaseUrl = props.meta?.fiatlessBaseUrl || "http://localhost:8080";
  return `${fiatlessBaseUrl.replace(/\/$/, "")}/${String(rawUrl).replace(/^\//, "")}`;
});
const fallbackInitial = computed(() => String(name.value).charAt(0).toUpperCase() || "?");
</script>
