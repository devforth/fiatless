<template><LiveUpdates :topics="topics" @change="refresh" /></template>

<script setup lang="ts">
import { onMounted } from "vue";
import adminforth from "@/adminforth";
import { callAdminForthApi } from "@/utils";
import { useCoreStore } from "@/stores/core";
import { useFiltersStore } from "@/stores/filters";
import LiveUpdates from "./LiveUpdates.vue";
import type { LiveTopic } from "./liveTopics";

// List-page injection for AdminForth's own lists.
const props = defineProps<{ meta?: { topics?: LiveTopic[] } }>();
const topics = props.meta?.topics ?? [];
const core = useCoreStore();
const filters = useFiltersStore();
let lastTotal: number | null = null;

// The row count under the list's own filters; null when it cannot be read.
async function countRows(): Promise<number | null> {
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: { source: "list", resourceId: core.resource?.resourceId, limit: 1, offset: 0, filters: filters.filters, sort: [] },
    });
    return typeof answer?.total === "number" ? answer.total : null;
  } catch {
    return null;
  }
}

// silentRefresh re-reads only the rows on screen; a full refresh shows new rows but blanks the table,
// so it runs only when the count moved.
async function refresh(): Promise<void> {
  const total = await countRows();
  const moved = total === null || total !== lastTotal;
  lastTotal = total;
  if (moved) await adminforth.list.refresh();
  else await adminforth.list.silentRefresh();
}

onMounted(async () => {
  lastTotal = await countRows();
});
</script>
