<template>
  <Dialog
    class="w-[600px]"
    header="Add EVM Blockchain"
    :buttons="[
      { label: 'Save', onclick: (dialog) => { saveBlockchain(); dialog.hide(); } },
      { label: 'Cancel', onclick: (dialog) => dialog.hide() },
    ]"
  >
    <template #trigger>
      <Button @click="openDialog" icon="flowbite:plus-solid">Add EVM Chain</Button>
    </template>

    <div class="space-y-4 p-4">
      <div>
      <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">Select EVM Chain from Registry</label>
      <Select class="w-full" v-model="selectedChainId" :options="chainOptions" @update:modelValue="onChainSelected" placeholder="Select a chain" />
    </div>

      <div v-if="selectedChain" class="space-y-3">
        <p class="text-xs text-gray-600 dark:text-gray-400">
          Select deployment-owned profile IDs that are already configured in the Fiatless backend. No endpoint URL,
          environment-variable name, mnemonic, or API key is sent by this form or stored in blockchain metadata.
        </p>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">Signer profile ID</label>
          <Input type="text" v-model="signerProfile" placeholder="evm-hot-a" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">Node profile ID</label>
          <Input type="text" v-model="nodeProfile" placeholder="polygon-node" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">Historical indexer profile ID</label>
          <Input type="text" v-model="indexerProfile" placeholder="polygon-indexer" />
        </div>
        <p
          class="text-xs"
          :class="isV1NativeAssetSupported ? 'text-amber-700 dark:text-amber-300' : 'text-red-700 dark:text-red-300'"
        >
          Dynamic EVM v1 supports native assets with exactly 18 decimals.
          <span v-if="selectedNativeDecimals === null">This registry entry does not declare decimals, so 18 will be used explicitly.</span>
          <span v-else>Selected registry value: {{ selectedNativeDecimals }}.</span>
        </p>
      </div>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue';
import { Select, Input, Dialog, Button } from '@/afcl';

const props = defineProps<{ 
  meta?: any;
  row?: any;
}>();
const emit = defineEmits<{ (e: 'callAction', payload?: any): void }>();

const availableChains = ref<any[]>([]);
const selectedChainId = ref<string>('');
const signerProfile = ref<string>('');
const nodeProfile = ref<string>('');
const indexerProfile = ref<string>('');

const selectedChain = computed(() => {
  return availableChains.value.find(c => c.chain_id === selectedChainId.value);
});

const chainOptions = computed(() => {
  return availableChains.value.map(c => ({
    label: c.name,
    value: c.chain_id
  }));
});

const selectedNativeDecimals = computed<number | null>(() => {
  const decimals = selectedChain.value?.native_currency?.decimals;
  return typeof decimals === 'number' ? decimals : null;
});

const isV1NativeAssetSupported = computed(() => {
  return selectedNativeDecimals.value === null || selectedNativeDecimals.value === 18;
});

function onChainSelected() {
  signerProfile.value = '';
  nodeProfile.value = '';
  indexerProfile.value = '';
}

async function openDialog() {
  try {
    const res = await fetch('/admin/api/blockchains/evm/available');
    const data = await res.json();
    availableChains.value = data.chains || [];
  } catch (err) {
    console.error("Failed to load available chains", err);
  }
}

async function saveBlockchain() {
  if (!selectedChain.value || !signerProfile.value || !nodeProfile.value || !indexerProfile.value) return;
  if (!isV1NativeAssetSupported.value) {
    console.error('Dynamic EVM v1 requires native_decimals=18');
    return;
  }

  const nc = selectedChain.value.native_currency || {};
  const payload = {
    name: selectedChain.value.name,
    symbol: selectedChain.value.chain,
    chain_id: selectedChain.value.chain_id,
    explorer_url: selectedChain.value.explorers && selectedChain.value.explorers.length > 0 ? selectedChain.value.explorers[0] : '',
    native_name: nc.name || selectedChain.value.name,
    native_symbol: nc.symbol || selectedChain.value.chain,
    native_decimals: 18,
    slip44: selectedChain.value.slip44 ?? 60,
    signer_profile: signerProfile.value,
    node_profile: nodeProfile.value,
    indexer_profile: indexerProfile.value
  };

  try {
    const res = await fetch('/admin/api/blockchains', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json'
      },
      body: JSON.stringify(payload)
    });
    
    if (res.ok) {
      window.location.reload(); 
    } else {
      console.error("Failed to save blockchain", await res.text());
    }
  } catch(e) {
    console.error("Failed to save blockchain", e);
  }
}

function click(payload: any) {
  emit('callAction', { ...props.row, ...(props.meta?.extra ?? {}) })
}

defineExpose({
  click
});
</script>
