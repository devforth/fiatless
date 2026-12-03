<template>
  <main class="console-page">
    <PageHeader title="Payout approval" />
    <div class="console-stack">
      <p role="status" class="sr-only">{{ live }}</p>
      <p v-if="!mayConfigure" class="s-muted m-0">Ask an administrator for access.</p>
      <p v-else-if="state === 'loading'" role="status" class="s-muted m-0">Loading…</p>
      <div v-else-if="state === 'error' || !settings" role="alert" class="s-card s-tile">
        <p class="s-bad m-0">The payout approval could not be read.</p>
        <button type="button" class="s-btn mt-3" @click="read">Try again</button>
      </div>
      <form v-else class="s-card s-tile approval-form" aria-labelledby="approval-title" novalidate @submit.prevent="save">
        <h2 id="approval-title" class="m-0 text-base font-semibold">When a payout waits for a person</h2>
        <p v-if="settings.mode === 'auto' && !settings.rates_enabled" class="s-warn m-0">
          USD prices are off on this install (RATES_ENABLED), so under Auto every payout waits for approval.
        </p>
        <p class="s-muted m-0">{{ settings.defaults ? "The shipped mode and limits: nobody has saved them yet." : changed }}</p>

        <fieldset class="approval-modes">
          <legend class="mb-2 font-semibold">Mode</legend>
          <label v-for="option in APPROVAL_MODES" :key="option.value" class="approval-mode">
            <input v-model="form.mode" type="radio" name="mode" :value="option.value" />
            <span><span class="block font-semibold">{{ option.label }}</span><span class="s-muted">{{ option.hint }}</span></span>
          </label>
        </fieldset>

        <fieldset class="approval-limits" :disabled="form.mode === 'manual'">
          <legend class="mb-2 font-semibold">Limits</legend>
          <p class="s-muted m-0 mb-2">What may leave without approval. A sweep never counts.</p>
          <div v-for="field in LIMIT_FIELDS" :key="field.name" class="approval-field">
            <label :for="`limit-${field.name}`">{{ field.label }}</label>
            <input :id="`limit-${field.name}`" v-model="form[field.name]" type="text" :name="field.name" required
              :inputmode="field.kind === 'usd' ? 'decimal' : 'numeric'" autocomplete="off"
              :aria-invalid="errors[field.name] ? 'true' : 'false'" :aria-describedby="`limit-${field.name}-error`"
              :class="['approval-input', INPUT, { 'border-consoleNegative': errors[field.name] }]" @blur="touched[field.name] = true" />
            <span :id="`limit-${field.name}-error`" class="s-bad text-sm">{{ errors[field.name] }}</span>
          </div>
        </fieldset>

        <div class="approval-field">
          <label for="approval-reason">Reason</label>
          <input id="approval-reason" v-model="form.reason" type="text" name="reason" required autocomplete="off"
            aria-describedby="approval-reason-hint" :class="['approval-input', INPUT]" />
          <span id="approval-reason-hint" class="s-muted text-sm">Kept in the audit log with your name.</span>
        </div>
        <p v-if="failure" role="alert" class="s-bad m-0">{{ failure }}</p>
        <div><button type="submit" class="s-btn s-btn-primary" :disabled="saving">{{ saving ? "Saving…" : "Save changes" }}</button></div>
      </form>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import PageHeader from "./PageHeader.vue";
import { can } from "./can";
import { formatConsoleDateTime } from "./consoleDate";
import { setPageTitle } from "./pageTitle";
import {
  APPROVAL_MODES, LIMIT_FIELDS, PAYOUT_LIMITS_DOOR, approvalSettingsOf, limitError, parseApprovalSettings,
  type ApprovalSettings,
} from "./payoutApproval";
import { errorMessageOf } from "./withdrawalForm";

onMounted(() => setPageTitle("Payout approval"));

// The console's text field, as AutoSweep.vue draws one.
const INPUT = "h-11 w-full rounded-lg border border-consoleLineStrong bg-consoleRaised px-3 text-consoleText";

const core = useCoreStore();
const mayConfigure = computed(() => can(core.adminUser, PAYOUT_LIMITS_DOOR));
const state = ref<"loading" | "ready" | "error">("loading");
const settings = ref<ApprovalSettings | null>(null);
const saving = ref(false);
const failure = ref("");
const live = ref("");

type LimitName = (typeof LIMIT_FIELDS)[number]["name"];
const form = reactive<Record<LimitName | "mode" | "reason", string>>({
  mode: "auto", destination_24h_usd: "", install_hour_usd: "", install_day_usd: "", install_hour_payouts: "",
  install_day_payouts: "", reason: "",
});
const touched = reactive<Record<string, boolean>>({});
// Shown once a field was left or a save was tried, never while typing.
const errors = computed(() => Object.fromEntries(LIMIT_FIELDS.map((field) =>
  [field.name, touched[field.name] ? limitError(field.kind, form[field.name]) : ""])));
const changed = computed(() => (settings.value?.by
  ? `Last changed by ${settings.value.by}, ${formatConsoleDateTime(settings.value.at)}.` : ""));

function fill(read: ApprovalSettings) {
  settings.value = read;
  form.mode = read.mode;
  for (const field of LIMIT_FIELDS) form[field.name] = String(read[field.name]);
  form.reason = "";
  for (const key of Object.keys(touched)) delete touched[key];
}

async function read() {
  if (!mayConfigure.value) return;
  state.value = "loading";
  try {
    const response = await fetch("/admin/api/payout-approval", { cache: "no-store", signal: AbortSignal.timeout(15000) });
    const read = response.ok ? approvalSettingsOf(await response.json()) : null;
    if (!read) throw new Error("unreadable");
    fill(read);
    state.value = "ready";
  } catch {
    state.value = "error";
  }
}

async function save() {
  if (saving.value) return;
  for (const field of LIMIT_FIELDS) touched[field.name] = true;
  const submission = { ...form, install_hour_payouts: Number(form.install_hour_payouts), install_day_payouts: Number(form.install_day_payouts) };
  const checked = parseApprovalSettings(submission);
  if (!checked.ok) {
    failure.value = checked.error;
    return;
  }
  saving.value = true;
  failure.value = "";
  try {
    const response = await fetch("/admin/api/payout-approval", {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(checked.value),
      cache: "no-store", signal: AbortSignal.timeout(15000),
    });
    const answer: unknown = await response.json().catch(() => null);
    const saved = response.ok ? approvalSettingsOf(answer) : null;
    if (saved) {
      fill(saved);
      live.value = "Saved. The next payout follows these settings.";
    } else {
      failure.value = errorMessageOf(answer, response.status);
    }
  } catch {
    failure.value = "The request did not complete. Reload the page to see what is saved.";
  } finally {
    saving.value = false;
  }
}

onMounted(read);
</script>

<style scoped>
.approval-form { display: grid; gap: 1.25rem; max-width: 40rem; }
.approval-modes, .approval-limits { border: 0; margin: 0; padding: 0; display: grid; gap: 0.75rem; }
.approval-limits:disabled { opacity: 0.6; }
.approval-mode { display: flex; gap: 0.75rem; align-items: flex-start; min-height: 2.75rem; }
.approval-mode input { margin-block-start: 0.3rem; }
.approval-field { display: grid; gap: 0.25rem; }
/* At least 16px, so a phone does not zoom into the field. */
.approval-input { font: inherit; font-size: max(1rem, 1em); }
</style>
