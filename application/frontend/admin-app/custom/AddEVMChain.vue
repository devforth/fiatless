<template>
  <!-- AdminForth's modal trigger wrapper is w-full; inside an inline-flex it
       shrinks to the button, so two dialogs share the list page's button row. -->
  <span v-if="mayConfigure" class="inline-flex">
  <Dialog class="fiatless-stage-dialog w-[600px] max-w-[calc(100vw-32px)]" header="Add EVM chain" :buttons="dialogButtons">
    <template #trigger>
      <Button class="h-8" @click="openDialog" icon="flowbite:plus-solid">Add EVM chain</Button>
    </template>

    <div class="space-y-4">
      <p class="text-[13px] text-consoleTextDim">Stages the network as pending. It composes on the next backend restart.</p>
      <p v-if="registryError" role="alert" class="rounded border border-pillNegativeEdge p-3 text-sm text-consoleNegative">
        {{ registryError }}
      </p>
      <div>
        <label class="block mb-1 text-sm font-medium text-consoleText text-consoleTextDim">Select EVM chain from the registry</label>
        <Select class="w-full" v-model="selectedChainId" :options="chainOptions" @update:modelValue="onChainSelected" placeholder="Select a chain" />
      </div>

      <div v-if="selectedChain" class="space-y-3">
        <p class="text-xs text-consoleTextDim">
          Use the testnet profile IDs registered by your operations team, with a node profile for
          chain {{ selectedChain.chain_id }}. No endpoint URL, mnemonic or API key is sent by this form.
        </p>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleText text-consoleTextDim">Signer profile ID</label>
          <Input type="text" fullWidth v-model="signerProfile" placeholder="evm-hot-a" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleText text-consoleTextDim">Node profile ID</label>
          <Input type="text" fullWidth v-model="nodeProfile" placeholder="polygon-node" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleText text-consoleTextDim">Historical indexer profile ID</label>
          <Input type="text" fullWidth v-model="indexerProfile" placeholder="polygon-indexer" />
        </div>
        <div>
          <label class="block mb-1 text-xs font-medium text-consoleText text-consoleTextDim">Coin type (SLIP-44)</label>
          <Input type="number" fullWidth v-model="slip44" />
          <p class="mt-1 text-xs text-consoleTextDim">
            60 is what EVM wallets and the built-in networks derive with on every chain. The treasury address derived
            at this coin type is bound immutably when the backend restarts.
            <span v-if="registrySlip44 !== null && registrySlip44 !== slip44">
              The registry lists {{ registrySlip44 }} for this chain; that is a registry label, not a derivation default.
            </span>
          </p>
        </div>
        <p
          class="text-xs"
          :class="isV1NativeAssetSupported ? 'text-consoleTextDim' : 'text-consoleNegative'"
        >
          Dynamic EVM v1 supports native assets with exactly 18 decimals.
          <span v-if="selectedNativeDecimals === null">This registry entry does not declare decimals, so 18 will be sent explicitly.</span>
          <span v-else>Selected registry value: {{ selectedNativeDecimals }}.</span>
        </p>
      </div>

      <p
        v-if="result"
        role="alert"
        class="rounded border p-3 text-sm"
        :class="result.ok
          ? 'border-pillPositiveEdge text-consolePositive text-consolePositive'
          : 'border-pillNegativeEdge text-consoleNegative text-consoleNegative'"
      >
        {{ result.message }}
      </p>
    </div>
  </Dialog>
  </span>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue';
import { Select, Input, Dialog, Button } from '@/afcl';
import { can } from './can';
import {
  DEFAULT_EVM_SLIP44,
  REQUIRED_NATIVE_DECIMALS,
  buildCreateEVMChainPayload,
  describeStagingResult,
  nativeDecimalsOf,
  type RegistryChain,
} from './addEVMChain';

const props = defineProps<{ adminUser?: unknown }>();

// The console route and the backend enforce the same key; this only decides rendering.
const mayConfigure = computed(() => can(props.adminUser, 'custom:blockchains.configure'));

const availableChains = ref<RegistryChain[]>([]);
const selectedChainId = ref<number | ''>('');
const signerProfile = ref('');
const nodeProfile = ref('');
const indexerProfile = ref('');
const slip44 = ref<number>(DEFAULT_EVM_SLIP44);
const registryError = ref('');
const result = ref<{ ok: boolean; message: string } | null>(null);
const saving = ref(false);

const selectedChain = computed(() => availableChains.value.find((c) => c.chain_id === selectedChainId.value));

const chainOptions = computed(() =>
  availableChains.value.map((c) => ({ label: `${c.name} (${c.chain_id})`, value: c.chain_id })),
);

const registrySlip44 = computed<number | null>(() => {
  const value = selectedChain.value?.slip44;
  return typeof value === 'number' && value > 0 ? value : null;
});

const selectedNativeDecimals = computed(() => nativeDecimalsOf(selectedChain.value));

const isV1NativeAssetSupported = computed(
  () => selectedNativeDecimals.value === null || selectedNativeDecimals.value === REQUIRED_NATIVE_DECIMALS,
);

// Once staged there is nothing to save again; closing reloads the list so
// the new row is on the screen the operator returns to.
const dialogButtons = computed(() =>
  result.value?.ok
    ? [{ label: 'Close', onclick: () => window.location.reload() }]
    : [
        {
          label: 'Cancel',
          onclick: (dialog: { hide: () => void }) => dialog.hide(),
          options: { variant: 'secondary', disabled: saving.value },
        },
        {
          label: 'Stage this chain',
          onclick: () => void saveBlockchain(),
          options: { disabled: !selectedChain.value || saving.value, loader: saving.value },
        },
      ],
);

function onChainSelected() {
  signerProfile.value = '';
  nodeProfile.value = '';
  indexerProfile.value = '';
  slip44.value = DEFAULT_EVM_SLIP44;
  result.value = null;
}

async function openDialog() {
  registryError.value = '';
  result.value = null;
  try {
    const res = await fetch('/admin/api/blockchains/evm/available');
    const data = (await res.json().catch(() => null)) as { chains?: RegistryChain[]; error?: unknown } | null;
    if (!res.ok) throw new Error(typeof data?.error === 'string' ? data.error : `HTTP ${res.status}`);
    availableChains.value = data?.chains ?? [];
  } catch (err) {
    registryError.value =
      `Could not load the chain registry: ${err instanceof Error ? err.message : String(err)}. ` +
      'The backend reads it from chainid.network.';
  }
}

async function saveBlockchain() {
  const built = buildCreateEVMChainPayload(selectedChain.value, {
    signer_profile: signerProfile.value,
    node_profile: nodeProfile.value,
    indexer_profile: indexerProfile.value,
    slip44: slip44.value,
  });
  if ('error' in built) {
    result.value = { ok: false, message: built.error };
    return;
  }
  saving.value = true;
  try {
    const res = await fetch('/admin/api/blockchains', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(built.payload),
    });
    const body = await res.json().catch(() => null);
    result.value = describeStagingResult(res.status, body, built.payload.name);
  } catch (err) {
    result.value = {
      ok: false,
      message: `${built.payload.name} was not staged: ${err instanceof Error ? err.message : String(err)}`,
    };
  } finally {
    saving.value = false;
  }
}
</script>
