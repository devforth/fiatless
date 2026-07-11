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

    <div v-if="selectedChain">
      <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">RPC Endpoint</label>
      <Select class="w-full" v-model="selectedRpcUrl" :options="rpcOptions" @update:modelValue="onRpcSelected" placeholder="Select an RPC" />
    </div>

    <div v-if="selectedRpcUrl && requiredVariables.length > 0" class="space-y-3">
      <label class="block mb-1 text-sm font-medium text-gray-900 dark:text-gray-300">Required Variables</label>
      <div v-for="v in requiredVariables" :key="v">
        <label class="block mb-1 text-xs font-medium text-gray-900 dark:text-gray-300">{{ v }}</label>
        <Input type="text" v-model="variables[v]" />
      </div>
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
const selectedRpcUrl = ref<string>('');
const variables = ref<Record<string, string>>({});

const selectedChain = computed(() => {
  return availableChains.value.find(c => c.chain_id === selectedChainId.value);
});

const chainOptions = computed(() => {
  return availableChains.value.map(c => ({
    label: c.name,
    value: c.chain_id
  }));
});

const rpcOptions = computed(() => {
  if (!selectedChain.value) return [];
  return selectedChain.value.rpcs.map((r: any) => ({
    label: r.url,
    value: r.url
  }));
});

const requiredVariables = computed(() => {
  if (!selectedChain.value || !selectedRpcUrl.value) return [];
  const rpc = selectedChain.value.rpcs.find((r: any) => r.url === selectedRpcUrl.value);
  return rpc && rpc.variables ? rpc.variables : [];
});

function onChainSelected() {
  selectedRpcUrl.value = '';
  variables.value = {};
}

function onRpcSelected() {
  variables.value = {};
}

async function openDialog() {
  try {
    const res = await fetch('/api/blockchains/evm/available');
    const data = await res.json();
    availableChains.value = data.chains || [];
  } catch (err) {
    console.error("Failed to load available chains", err);
  }
}

async function saveBlockchain() {
  if (!selectedChain.value || !selectedRpcUrl.value) return;

  const nc = selectedChain.value.native_currency || {};
  const payload = {
    name: selectedChain.value.name,
    symbol: selectedChain.value.chain,
    chain_id: selectedChain.value.chain_id,
    rpc_url: selectedRpcUrl.value,
    variables: variables.value,
    explorer_url: selectedChain.value.explorers && selectedChain.value.explorers.length > 0 ? selectedChain.value.explorers[0] : '',
    native_name: nc.name || selectedChain.value.name,
    native_symbol: nc.symbol || selectedChain.value.chain,
    native_decimals: nc.decimals || 18,
    slip44: selectedChain.value.slip44 || 0
  };

  try {
    const res = await fetch('/api/blockchains', {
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
