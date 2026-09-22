<template>
  <section class="mb-5 space-y-4 rounded-md border border-consoleLineStrong bg-consoleSurface p-5 text-consoleText" aria-labelledby="confirmation-policy-heading" :aria-busy="loading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="confirmation-policy-heading" class="text-base font-semibold text-consoleText">
          Active rule
        </h2>
        <p class="mt-1 text-sm leading-6 text-consoleTextDim">
          What this network requires before a deposit is confirmed.
        </p>
      </div>
      <!-- AdminForth's modal trigger wrapper is w-full; inside an inline-flex it shrinks back to the button. -->
      <span v-if="maySet" class="inline-flex">
      <Dialog
        class="w-[calc(100vw-2rem)] max-w-[520px]"
        header="Change the confirmation rule"
        :buttons="footerButtons"
        :closeByClickOutside="false"
      >
        <!-- The trigger slot, not a ref: afcl Modal only opens from its trigger here (the ref is not bound through Dialog's v-if). -->
        <template #trigger>
          <Button variant="secondary" :disabled="loading" @click="openDialog">Change rule</Button>
        </template>

        <div class="space-y-3 text-consoleText">
          <p class="text-sm text-consoleTextDim">
            Currently <strong>{{ policy?.required_confirmation_count }}</strong> confirmations.
          </p>
          <label class="block text-sm font-medium">
            Required confirmations
            <Input v-model="nextCount" type="number" :min="1" :max="1000" class="mt-1 w-full" />
          </label>
          <label class="block text-sm font-medium">
            Why
            <Input v-model="reason" placeholder="Recorded against this version, permanently" class="mt-1 w-full" />
          </label>
          <p
            v-if="lowering"
            role="alert"
            class="rounded border border-pillWarningEdge bg-pillWarningFill p-2 text-sm text-consoleWarning"
          >
            Lowering the bar credits deposits on less finality. A reorg can still take back money
            released under the lower rule.
          </p>
          <p v-if="submitError" role="alert" class="text-sm text-consoleNegative">{{ submitError }}</p>
        </div>
      </Dialog>
      </span>
    </div>

    <Skeleton v-if="loading" class="h-20 w-full" />
    <p v-else-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <template v-else-if="policy">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <span class="text-3xl font-semibold tabular-nums text-consoleText">
          {{ policy.required_confirmation_count ?? policy.target_phase }}
        </span>
        <span class="text-sm text-consoleTextDim">
          {{ policy.mode === "count" ? "confirmations" : `target phase (${policy.mode})` }}
        </span>
        <span class="text-sm text-consoleTextDim">· version {{ policy.version }}</span>
      </div>
      <p class="max-w-[80ch] text-sm leading-6 text-consoleTextDim">
        Changing the rule creates a new version. Transactions already detected keep their original rule.
      </p>
      <p v-if="policy.mode !== 'count'" class="text-sm text-consoleTextDim">
        Only count-based rules are editable here.
      </p>
    </template>
    <p v-else class="text-sm text-consoleTextDim">
      This network has no active policy; it is not provisioned.
    </p>

  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { Button, Dialog, Input, Skeleton } from "@/afcl";
import { can } from "./can";

// Read from the backend: the console's DB role has no grant on confirmation_policies. maySet only hides the button.
const props = defineProps<{
  record: Record<string, unknown>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: unknown;
}>();

type Policy = {
  version: number;
  mode: string;
  required_confirmation_count: number | null;
  target_phase: string | null;
};

const policy = ref<Policy | null>(null);
const loading = ref(true);
const error = ref("");
const nextCount = ref<string | number>("");
const reason = ref("");
const submitting = ref(false);
const submitError = ref("");

const blockchainId = computed(() => {
  const value = props.record?.blockchain_id;
  if (typeof value === "string") return value;
  // AdminForth rewrites a foreignResource column to { label, pk }.
  if (value && typeof value === "object") {
    const pk = (value as { pk?: unknown }).pk;
    if (typeof pk === "string") return pk;
  }
  return "";
});

const maySet = computed(
  () =>
    can(props.adminUser, "custom:confirmation_policy.configure") &&
    policy.value?.mode === "count",
);
const lowering = computed(() => {
  const next = Number(nextCount.value);
  const current = policy.value?.required_confirmation_count;
  return Number.isFinite(next) && typeof current === "number" && next > 0 && next < current;
});
const canSubmit = computed(() => {
  const next = Number(nextCount.value);
  return (
    !submitting.value &&
    reason.value.trim().length > 0 &&
    Number.isInteger(next) &&
    next >= 1 &&
    next <= 1000 &&
    next !== policy.value?.required_confirmation_count
  );
});

// The trigger opens the modal; this only resets the form so a second visit starts clean.
function openDialog() {
  nextCount.value = policy.value?.required_confirmation_count ?? "";
  reason.value = "";
  submitError.value = "";
}

// afcl passes each footer button the dialog; that is the only way to close it after a submit.
const footerButtons = computed(() => [
  {
    label: `Activate version ${(policy.value?.version ?? 0) + 1}`,
    onclick: (dialog: { hide: () => void }) => void submit(dialog),
    options: { disabled: !canSubmit.value, loader: submitting.value },
  },
  {
    label: "Cancel",
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
    options: { mode: "secondary", disabled: submitting.value },
  },
]);

async function load() {
  loading.value = true;
  error.value = "";
  try {
    const response = await fetch("/admin/api/networks", { cache: "no-store" });
    if (!response.ok) {
      error.value = "The confirmation rule is unavailable";
      return;
    }
    const body = await response.json();
    const rows: Record<string, unknown>[] = Array.isArray(body?.data) ? body.data : [];
    const network = rows.find((row) => row.id === blockchainId.value);
    policy.value = (network?.confirmation_policy as Policy) ?? null;
  } catch (cause: unknown) {
    console.error(`confirmation policy load failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    error.value = "The confirmation rule is unavailable";
  } finally {
    loading.value = false;
  }
}

async function submit(dialog: { hide: () => void }) {
  submitting.value = true;
  submitError.value = "";
  try {
    const response = await fetch(
      `/admin/api/blockchains/${encodeURIComponent(blockchainId.value)}/confirmation-policy`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          required_confirmation_count: Number(nextCount.value),
          change_reason: reason.value.trim(),
        }),
      },
    );
    const body = await response.json().catch(() => ({}));
    if (!response.ok) {
      submitError.value = body?.error || "The change was refused";
      return;
    }
    dialog.hide();
    await load();
    // The head row on screen is now a version behind; reload rather than patch it.
    window.location.reload();
  } catch (cause: unknown) {
    console.error(`confirmation policy change failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    submitError.value = "The change could not be submitted";
  } finally {
    submitting.value = false;
  }
}

onMounted(() => {
  if (!blockchainId.value) {
    error.value = "The confirmation rule is unavailable";
    loading.value = false;
    return;
  }
  void load();
});
</script>
