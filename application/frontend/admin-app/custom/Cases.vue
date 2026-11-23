<template>
  <main class="console-page">
    <div class="console-stack">
      <p v-if="!tabs.length" class="s-muted m-0">Ask an administrator for access.</p>
      <template v-else>
        <Segmented v-model="tab" label="Cases" :options="tabs" />
        <template v-if="tab === 'payouts'">
          <ReconciliationCases v-if="can(core.adminUser, 'outbound_reconciliation_cases:list')" embedded />
          <ReorgCases v-if="can(core.adminUser, 'outbound_canonical_reorg_cases:list')" embedded />
        </template>
        <section v-else-if="tab === 'treasury'" aria-labelledby="cases-treasury">
          <h2 id="cases-treasury" class="sr-only">Treasury</h2>
          <LiveUpdates :topics="['balances']" @change="readIncidents" />
          <p v-if="incidentError" role="alert" class="s-bad m-0">{{ incidentError }}</p>
          <ul v-if="incidents.length" role="list" class="s-lines"><TreasuryIncidents :incidents="incidents" @acknowledged="readIncidents" /></ul>
          <p v-else-if="incidentsRead" class="s-card s-muted m-0 px-4 py-4">No open cases</p>
        </section>
        <section v-else-if="tab === 'gaps'" aria-labelledby="cases-gaps" class="s-card px-4 py-2">
          <h2 id="cases-gaps" class="sr-only">Deposit gaps</h2>
          <a :href="`${CONSOLE_BASE_URL}/resource/deposit_gaps`" class="s-link">
            Open deposit gaps
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9.5 6l6 6-6 6" /></svg>
          </a>
        </section>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import LiveUpdates from "./LiveUpdates.vue";
import ReconciliationCases from "./ReconciliationCases.vue";
import ReorgCases from "./ReorgCases.vue";
import Segmented from "./Segmented.vue";
import TreasuryIncidents from "./TreasuryIncidents.vue";
import { can } from "./can";
import { CASE_TABS, caseTabOf } from "./caseKinds";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import type { Incident } from "./treasuryIncidents";

// The container: wave 2 rebuilds each tab's contents (Arrivals and Sweeps among them) without touching the route.
const core = useCoreStore();
const route = useRoute();
const router = useRouter();

const READS: Record<string, readonly string[]> = {
  payouts: ["outbound_reconciliation_cases:list", "outbound_canonical_reorg_cases:list"],
  treasury: ["custom:balances.read"],
  gaps: ["deposit_gaps:list"],
};
const tabs = computed(() => CASE_TABS.filter((entry) => (READS[entry.id] ?? []).some((key) => can(core.adminUser, key))));
const asked = () => caseTabOf(route.query.tab ?? route.meta.tab);
const tab = ref(tabs.value.some((entry) => entry.id === asked()) ? asked() : (tabs.value[0]?.id ?? "payouts"));

const incidents = ref<Incident[]>([]);
const incidentsRead = ref(false);
const incidentError = ref("");

async function readIncidents() {
  try {
    const response = await fetch("/admin/api/treasury-incidents", { cache: "no-store", signal: AbortSignal.timeout(15000) });
    if (!response.ok) throw new Error(String(response.status));
    const body = await response.json();
    incidents.value = Array.isArray(body.incidents) ? body.incidents : [];
    incidentError.value = "";
  } catch {
    incidentError.value = "Could not read treasury incidents.";
  } finally {
    incidentsRead.value = true;
  }
}

watch(tab, (value) => {
  void router.replace({ query: { ...route.query, tab: value } });
  if (value === "treasury" && !incidentsRead.value) void readIncidents();
});
onMounted(() => {
  if (tab.value === "treasury") void readIncidents();
});
</script>
