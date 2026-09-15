<template>
  <section class="mt-6 space-y-4 text-gray-900 dark:text-gray-100" aria-labelledby="confirmation-policy-heading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="confirmation-policy-heading" class="text-lg font-semibold text-gray-900 dark:text-gray-100">
          Active rule
        </h2>
        <p class="text-sm text-gray-500 dark:text-gray-400">
          What this network requires before a deposit counts as money.
        </p>
      </div>
      <!-- AdminForth's modal trigger wrapper is w-full (Modal.vue:4), which
           drops the button out of this header row; inside an inline-flex it
           shrinks to the button again. Same wrapper AddEVMChain.vue uses. -->
      <span v-if="maySet" class="inline-flex">
      <Dialog
        class="w-[520px]"
        header="Change the confirmation rule"
        :buttons="footerButtons"
        :closeByClickOutside="false"
      >
        <!-- The TRIGGER SLOT, not a template ref. afcl Modal only opens from its
             own trigger wrapper's click or from the exposed open() on a ref that
             this build does not bind through Dialog's v-if -- every dialog in
             this directory that actually opens uses this shape. -->
        <template #trigger>
          <Button variant="secondary" :disabled="loading" @click="openDialog">Change</Button>
        </template>

        <div class="space-y-3 text-gray-900 dark:text-gray-100">
          <p class="text-sm text-gray-500 dark:text-gray-400">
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
            class="rounded border border-amber-300 bg-amber-50 p-2 text-sm text-amber-800 dark:border-amber-700 dark:bg-amber-950 dark:text-amber-200"
          >
            Lowering the bar credits deposits on less finality. A reorg can still take back money
            released under the lower rule.
          </p>
          <p v-if="submitError" role="alert" class="text-sm text-red-700 dark:text-red-300">{{ submitError }}</p>
        </div>
      </Dialog>
      </span>
    </div>

    <Skeleton v-if="loading" class="h-20 w-full" />
    <p v-else-if="error" role="alert" class="text-sm text-red-700 dark:text-red-300">{{ error }}</p>
    <template v-else-if="policy">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <span class="text-3xl font-semibold tabular-nums text-gray-900 dark:text-gray-100">
          {{ policy.required_confirmation_count ?? policy.target_phase }}
        </span>
        <span class="text-sm text-gray-500 dark:text-gray-400">
          {{ policy.mode === "count" ? "confirmations" : `target phase (${policy.mode})` }}
        </span>
        <span class="text-sm text-gray-500 dark:text-gray-400">· version {{ policy.version }}</span>
      </div>
      <p class="text-sm text-gray-500 dark:text-gray-400">
        A policy version is immutable. Changing the rule adds the next version and moves the
        pointer; every transaction keeps the version it was detected under, so nothing already
        credited is re-judged.
      </p>
      <p v-if="policy.mode !== 'count'" class="text-sm text-gray-500 dark:text-gray-400">
        Only count-based rules are editable here.
      </p>
    </template>
    <p v-else class="text-sm text-gray-500 dark:text-gray-400">
      This network has no active policy; it is not provisioned.
    </p>

  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { Button, Dialog, Input, Skeleton } from "@/afcl";
import { can } from "./can";

// The live rule for one network, and the door that changes it.
//
// The rule itself is NOT read from the database: confirmation_policies carries
// no grant for the console's role, so the head row this page is built on names
// a policy it cannot open. The backend already publishes the resolved policy
// per network, and that is what this reads.
//
// `maySet` only hides a button. The console route and the backend both enforce
// custom:confirmation_policy.configure; a session that reaches the endpoint
// anyway gets a 403.
const props = defineProps<{
  record: Record<string, unknown>;
  resource?: unknown;
  // A session, not a role: can() reads adminUser.permissions (custom/can.ts).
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
// afcl Dialog wraps Modal, whose visibility is its own `isModalOpen` ref:
// mounting it does not open it, only the exposed open()/close() do.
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

// A grant a role may hold, not a role name; the mode half is a separate concern.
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

/**
 * The trigger wrapper opens the modal; this only resets what the form shows, so
 * a second visit does not inherit the last attempt's number, reason or error.
 */
function openDialog() {
  nextCount.value = policy.value?.required_confirmation_count ?? "";
  reason.value = "";
  submitError.value = "";
}

/**
 * afcl hands each footer button the dialog itself, which is how a successful
 * submit closes it -- there is no ref to call close() on.
 */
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
    // The head row on screen is now a version behind; a reload is the honest
    // way to show what the database holds rather than patching the row here.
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
