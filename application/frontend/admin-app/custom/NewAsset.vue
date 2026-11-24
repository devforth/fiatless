<template>
  <!-- An item of the Assets page's More menu: the item is the dialog's trigger. A new asset has no network until a token
       is added to it. -->
  <span v-if="mayCreate" class="block">
  <Dialog class="w-[480px] max-w-[calc(100vw-32px)]" header="New asset" :buttons="buttons">
    <template #trigger>
      <button type="button" class="s-item" @click="reset">New asset</button>
    </template>
    <div class="space-y-4">
      <template v-if="!created">
        <div class="grid gap-3 sm:grid-cols-3">
          <label class="block"><span class="s-muted mb-1 block">Code</span><Input type="text" fullWidth v-model="code" /></label>
          <label class="block"><span class="s-muted mb-1 block">Name</span><Input type="text" fullWidth v-model="name" /></label>
          <label class="block"><span class="s-muted mb-1 block">Symbol</span><Input type="text" fullWidth v-model="symbol" /></label>
        </div>
        <p v-if="error" role="alert" class="s-bad m-0">{{ error }}</p>
      </template>
      <p v-else role="status" class="s-good m-0 font-semibold">{{ created }}</p>
    </div>
  </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { Dialog, Input } from "@/afcl";
import { can } from "./can";
import { buildCoinRequest, serverListingNote } from "./addToken";
import { runtimeModeMeta } from "./deploymentMode";
import { errorMessageOf } from "./withdrawalForm";

const props = defineProps<{ adminUser?: unknown }>();
const emit = defineEmits<{ (e: "done"): void }>();
const core = useCoreStore();

// The console route and the backend enforce the same key; this only decides rendering. Mainnet has no such route.
const mayCreate = computed(() => !serverListingNote(runtimeModeMeta(core.config)) && can(props.adminUser, "coins:create"));

const code = ref("");
const name = ref("");
const symbol = ref("");
const error = ref("");
const created = ref("");
const busy = ref(false);
const ready = computed(() => code.value.trim() !== "" && name.value.trim() !== "" && symbol.value.trim() !== "");

const buttons = computed(() =>
  created.value
    ? [{ label: "Close", onclick: (dialog: { hide: () => void }) => dialog.hide() }]
    : [
        { label: "Cancel", onclick: (dialog: { hide: () => void }) => dialog.hide(), options: { variant: "secondary" } },
        { label: "Create asset", onclick: () => void create(), options: { disabled: !ready.value || busy.value, loader: busy.value } },
      ],
);

// Each opening starts empty.
function reset() {
  code.value = name.value = symbol.value = error.value = created.value = "";
}

async function create() {
  const request = buildCoinRequest({ code: code.value, name: name.value, symbol: symbol.value });
  if (!request.ok) {
    error.value = request.error;
    return;
  }
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    const response = await fetch("/admin/api/coins", {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(request.body),
    });
    const body: unknown = await response.json().catch(() => null);
    if (response.status === 201) {
      created.value = `${request.body.symbol} created`;
      emit("done");
    } else {
      error.value = response.status === 409 ? "This asset already exists" : errorMessageOf(body, response.status);
    }
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    busy.value = false;
  }
}
</script>
