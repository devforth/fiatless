<template>
  <Dialog
    v-if="mayCreate"
    class="w-[640px]"
    header="New withdrawal"
    :buttons="footerButtons"
    :closeByClickOutside="false"
  >
    <template #trigger>
      <Button @click="openDialog" icon="hugeicons:money-send-square">New withdrawal</Button>
    </template>

    <div class="space-y-4 text-sm">
      <p class="text-xs text-gray-600 dark:text-gray-400">
        The console's service key belongs to the default project, so this is a withdrawal by that
        project, paid from its treasury. It is queued here; the outbound lane signs and broadcasts
        it on its own schedule.
      </p>

      <template v-if="step === 'form'">
        <p v-if="catalogError" class="text-red-700 dark:text-red-300">{{ catalogError }}</p>
        <p v-else-if="catalogLoaded && !catalog.length" class="text-gray-600 dark:text-gray-400">
          No assets are configured.
        </p>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">Asset</label>
          <Select class="w-full" v-model="assetId" :options="catalog" placeholder="Select an asset" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">
            Amount<span v-if="asset"> ({{ asset.symbol }})</span>
          </label>
          <Input type="text" v-model="amount" placeholder="12.5" />
          <p v-if="amount.trim() !== '' && !amountCheck.ok" class="mt-1 text-xs text-red-700 dark:text-red-300">
            {{ amountCheck.error }}
          </p>
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">
            Destination address<span v-if="asset?.destinationType === 'wallet_owner'">
              (the wallet owner, not a token account)</span>
          </label>
          <Input type="text" v-model="address" placeholder="" />
        </div>
        <div v-if="asset?.usesTag">
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">
            Destination tag (optional)
          </label>
          <Input type="text" v-model="tag" placeholder="12345" />
          <p v-if="tag.trim() !== '' && !tagCheck.ok" class="mt-1 text-xs text-red-700 dark:text-red-300">
            {{ tagCheck.error }}
          </p>
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">Fee policy</label>
          <Select class="w-full" v-model="feePolicy" :options="feePolicyOptions" />
        </div>
      </template>

      <template v-else-if="step === 'confirm'">
        <p class="font-medium">{{ summary }}</p>
        <p class="text-xs text-amber-700 dark:text-amber-300">
          This moves real funds on a real chain once the lane broadcasts it, and it cannot be
          recalled afterwards. Read the address once more.
        </p>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">
            Reason (kept in the audit trail)
          </label>
          <Textarea v-model="reason" placeholder="Why this withdrawal is being made" />
        </div>
        <p v-if="failure" class="text-red-700 dark:text-red-300">{{ failure }}</p>
      </template>

      <template v-else-if="step === 'done'">
        <p>
          Withdrawal <span class="font-mono">{{ result?.id }}</span> is
          <span class="font-medium">{{ result?.status }}</span>.
        </p>
        <p class="text-xs text-gray-600 dark:text-gray-400">Done refreshes the list.</p>
      </template>

      <template v-else>
        <p class="text-red-700 dark:text-red-300">{{ failure }}</p>
        <p>
          The withdrawal may or may not have been queued. Check the list before doing anything
          else. Retry re-sends this same submission under the same idempotency key, which the
          backend recognises: it will not queue a second withdrawal.
        </p>
      </template>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Button, Dialog, Input, Select, Textarea } from "@/afcl";
import { can } from "./can";
import {
  assetOptions,
  describeWithdrawal,
  errorMessageOf,
  FEE_POLICIES,
  mintSubmissionId,
  validateAddress,
  validateAmount,
  validateTag,
  type AssetOption,
  type FeePolicy,
} from "./withdrawalForm";

const props = defineProps<{ adminUser?: unknown }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayCreate = computed(() => can(props.adminUser, "custom:withdrawals.create"));

type Step = "form" | "confirm" | "done" | "unknown";

const step = ref<Step>("form");
const catalog = ref<AssetOption[]>([]);
const catalogLoaded = ref(false);
const catalogError = ref("");
const assetId = ref<string | null>(null);
const amount = ref("");
const address = ref("");
const tag = ref("");
const feePolicy = ref<FeePolicy>("normal");
const reason = ref("");
const submissionId = ref("");
const sending = ref(false);
const failure = ref("");
const result = ref<{ id: string; status: string } | null>(null);

const feePolicyOptions = FEE_POLICIES.map((policy) => ({ label: policy, value: policy }));

const asset = computed(() => catalog.value.find((option) => option.value === assetId.value) ?? null);
const amountCheck = computed(() => validateAmount(amount.value.trim(), asset.value?.decimals ?? null));
const addressCheck = computed(() => validateAddress(address.value));
const tagCheck = computed(() =>
  asset.value?.usesTag ? validateTag(tag.value.trim()) : { ok: true as const, value: null },
);
const formValid = computed(
  () => asset.value !== null && amountCheck.value.ok && addressCheck.value.ok && tagCheck.value.ok,
);
const summary = computed(() => {
  const checkedAmount = amountCheck.value;
  const checkedAddress = addressCheck.value;
  const checkedTag = tagCheck.value;
  if (!asset.value || !checkedAmount.ok || !checkedAddress.ok || !checkedTag.ok) return "";
  return describeWithdrawal({
    amount: checkedAmount.value,
    symbol: asset.value.symbol,
    network: asset.value.network,
    address: checkedAddress.value,
    tag: checkedTag.value,
    feePolicy: feePolicy.value,
  });
});
const canConfirm = computed(() => reason.value.trim() !== "" && !sending.value);

const footerButtons = computed(() => {
  const dismiss = (label: string) => ({
    label,
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
    options: { mode: "secondary" },
  });
  switch (step.value) {
    case "form":
      return [{ label: "Review", onclick: review, options: { disabled: !formValid.value } }, dismiss("Cancel")];
    case "confirm":
      return [
        { label: "Confirm and queue", onclick: submit, options: { disabled: !canConfirm.value } },
        { label: "Back", onclick: back, options: { mode: "secondary", disabled: sending.value } },
      ];
    case "done":
      return [{ label: "Done", onclick: () => window.location.reload() }];
    default:
      return [
        { label: "Retry this submission", onclick: submit, options: { disabled: sending.value } },
        dismiss("Close"),
      ];
  }
});

/** Every page of a catalog collection, through the console's read-only proxy. */
async function readAll(collection: "assets" | "networks"): Promise<unknown[]> {
  const items: unknown[] = [];
  let cursor: string | null = null;
  do {
    const query = new URLSearchParams({ limit: "100" });
    if (cursor) query.set("cursor", cursor);
    const response = await fetch(`/admin/api/${collection}?${query}`, { cache: "no-store" });
    const page = await response.json().catch(() => null);
    if (!response.ok) throw new Error(errorMessageOf(page, response.status));
    items.push(...(page?.data ?? []));
    cursor = page?.page?.next_cursor ?? null;
  } while (cursor);
  return items;
}

async function openDialog() {
  step.value = "form";
  assetId.value = null;
  amount.value = "";
  address.value = "";
  tag.value = "";
  feePolicy.value = "normal";
  reason.value = "";
  submissionId.value = "";
  sending.value = false;
  failure.value = "";
  result.value = null;
  catalog.value = [];
  catalogLoaded.value = false;
  catalogError.value = "";
  try {
    const [assets, networks] = await Promise.all([readAll("assets"), readAll("networks")]);
    catalog.value = assetOptions(assets, networks);
  } catch (error: unknown) {
    catalogError.value = `Could not load assets: ${error instanceof Error ? error.message : String(error)}`;
  } finally {
    catalogLoaded.value = true;
  }
}

/**
 * The submission id is minted HERE, once, when the operator moves to the
 * confirmation step, and it is the backend's Idempotency-Key from then on: a
 * double-click on Confirm and a retry after a lost response both send it
 * again, and the backend answers with the one withdrawal it already queued.
 * Going back to the form re-mints on the next Review, because a changed body
 * under the old key would be refused as a conflict. api/withdrawals.ts has the
 * full reasoning.
 */
function review() {
  if (!formValid.value) return;
  submissionId.value = mintSubmissionId();
  failure.value = "";
  step.value = "confirm";
}

function back() {
  step.value = "form";
  failure.value = "";
}

async function submit() {
  const checkedAmount = amountCheck.value;
  const checkedAddress = addressCheck.value;
  const checkedTag = tagCheck.value;
  if (!asset.value || !checkedAmount.ok || !checkedAddress.ok || !checkedTag.ok || !canConfirm.value) return;
  sending.value = true;
  failure.value = "";
  const body = {
    submission_id: submissionId.value,
    asset_id: asset.value.value,
    amount: checkedAmount.value,
    destination: { type: asset.value.destinationType, address: checkedAddress.value, tag: checkedTag.value },
    fee_policy: feePolicy.value,
    reason: reason.value.trim(),
  };
  let response: Response;
  try {
    response = await fetch("/admin/api/withdrawals", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
  } catch {
    // Nothing came back, so the backend may have queued it. The operator
    // checks the list first; Retry re-sends this submission under its key.
    failure.value = "The request did not complete.";
    step.value = "unknown";
    sending.value = false;
    return;
  }
  const payload = await response.json().catch(() => null);
  sending.value = false;
  if (response.status === 502 || response.status === 504) {
    // The console (502) or a proxy in front of it (504) lost the backend
    // mid-call: the same uncertainty as a fetch that threw.
    failure.value = errorMessageOf(payload, response.status);
    step.value = "unknown";
    return;
  }
  if (!response.ok) {
    // A refusal, in the backend's (or the console's) words, unchanged.
    failure.value = errorMessageOf(payload, response.status);
    step.value = "confirm";
    return;
  }
  result.value = { id: String(payload?.id ?? ""), status: String(payload?.status ?? "") };
  step.value = "done";
}
</script>
