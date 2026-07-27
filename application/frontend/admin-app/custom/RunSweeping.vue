<template>
  <Dialog
    class="w-[600px]"
    header="Run Sweeping"
    :buttons="[
      { label: 'Start sweeping', onclick: (dialog) => onStart(dialog) },
      { label: 'Cancel', onclick: (dialog) => dialog.hide() },
    ]"
  >
    <template #trigger>
      <Button @click="openDialog">Run Sweeping</Button>
    </template>

    <div class="space-y-4 p-4">
      <div>
        <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">Blockchain</label>
        <Select
          class="w-full"
          v-model="blockchainId"
          :options="blockchainOptions"
          @update:modelValue="onBlockchainChange"
          placeholder="Select a blockchain"
        />
      </div>

      <div v-if="blockchainId">
        <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">Token</label>
        <Select class="w-full" v-model="tokenId" :options="tokenOptions" placeholder="Select a token" />
      </div>

      <div v-if="tokenId">
        <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">
          Minimum amount{{ selectedToken ? ` (${selectedToken.symbol})` : "" }}
        </label>
        <Input class="w-full" type="number" v-model="minAmount" placeholder="e.g. 10" />
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
          Only wallets holding at least this much are swept.
        </p>
      </div>

      <div v-if="tokenId">
        <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">Target wallet</label>
        <Input class="w-full" type="text" v-model="targetWallet" placeholder="Destination address" />
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
          Where funds are consolidated. Leave empty to use the main wallet.
        </p>
      </div>

      <p v-if="error" class="text-sm text-red-600 dark:text-red-400">{{ error }}</p>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { ref, computed } from "vue";
import { Select, Input, Dialog, Button } from "@/afcl";
import { callAdminForthApi } from "@/utils";
import { isPositiveExactDecimal } from "./exactDecimal";

const blockchains = ref<any[]>([]);
const blockchainId = ref<string>("");
const tokenId = ref<string>("");
const minAmount = ref<string>("");
const targetWallet = ref<string>("");
const error = ref<string>("");
const submitting = ref(false);

const blockchainOptions = computed(() =>
  blockchains.value.map((b) => ({ label: `${b.name} (${b.network})`, value: b.id })),
);

const selectedBlockchain = computed(
  () => blockchains.value.find((b) => b.id === blockchainId.value) || null,
);

const tokenOptions = computed(() =>
  (selectedBlockchain.value?.tokens || []).map((t: any) => ({
    label: t.isNative ? `${t.symbol} (native)` : t.symbol,
    value: t.id,
  })),
);

const selectedToken = computed(
  () => (selectedBlockchain.value?.tokens || []).find((t: any) => t.id === tokenId.value) || null,
);

async function openDialog() {
  error.value = "";
  const res = await callAdminForthApi({ path: "/sweeping_options", method: "GET" });
  if (!res || res.error) {
    error.value = res?.error || "Failed to load blockchains";
    return;
  }
  blockchains.value = res.blockchains || [];
}

function onBlockchainChange() {
  // Tokens depend on the chosen blockchain — reset the selection.
  tokenId.value = "";
}

async function onStart(dialog: any) {
  if (submitting.value) return;
  error.value = "";
  if (!blockchainId.value) {
    error.value = "Select a blockchain";
    return;
  }
  if (!tokenId.value) {
    error.value = "Select a token";
    return;
  }
  if (!isPositiveExactDecimal(minAmount.value)) {
    error.value = "Enter a positive minimum amount";
    return;
  }

  submitting.value = true;
  try {
    const res = await callAdminForthApi({
      path: "/start_sweeping",
      method: "POST",
      body: {
        blockchainId: blockchainId.value,
        tokenId: tokenId.value,
        minAmount: minAmount.value,
        targetWallet: targetWallet.value.trim(),
      },
    });
    if (!res || res.error) {
      error.value = res?.error || "Failed to start sweeping";
      return;
    }
    // The new PENDING session appears once the list reloads.
    dialog.hide();
    window.location.reload();
  } finally {
    submitting.value = false;
  }
}
</script>
