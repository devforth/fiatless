<template>
  <!-- A network halted by its treasury binding: what it is and its two ways on, restoring the seed or starting over. -->
  <section v-if="halted.length" :aria-labelledby="titleId" class="binding-banner">
    <h2 :id="titleId" class="binding-title">
      <svg
        width="20"
        height="20"
        viewBox="0 0 24 24"
        fill="none"
        stroke="#FF8A80"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
        class="flex-none"
      >
        <path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" />
      </svg>
      {{ title }}
    </h2>
    <ul role="list" class="binding-list">
      <li v-for="binding in halted" :key="binding.network_id" class="binding-item">
        <p class="m-0">
          <strong v-if="showNetwork && halted.length > 1">{{ nameOf(binding) }}: </strong>
          <template v-if="binding.state === 'restart_pending'">Started over. {{ RESTART_STEP }}</template>
          <template v-else-if="binding.state === 'bound'"
            >Its node no longer has the chain this network was read on, so nothing moves here. If the node is syncing or
            on another network, fix it and clear the halt; start the network over only if the test network itself was
            reset.</template
          >
          <template v-else
            >This seed derives another treasury. Nothing is paid, swept or issued here until you act.</template
          >
        </p>
        <dl v-if="binding.bound_address" class="binding-pairs">
          <div>
            <dt>Bound treasury</dt>
            <dd>{{ binding.bound_address }}</dd>
          </div>
          <div v-if="binding.derived_address">
            <dt>This seed's treasury</dt>
            <dd>{{ binding.derived_address }}</dd>
          </div>
        </dl>
        <div v-if="binding.start_over" class="binding-actions">
          <details v-if="binding.state === 'halted'" class="binding-restore">
            <summary>Restore the right seed</summary>
            <ol>
              <li v-for="step in RESTORE_STEPS" :key="step.text">
                {{ step.text }}<code v-if="step.command" class="binding-command">{{ step.command }}</code>
              </li>
            </ol>
          </details>
          <StartNetworkOver
            v-if="mayRebind && binding.bound_address"
            :network-id="binding.network_id"
            :name="nameOf(binding)"
            :bound="binding.bound_address"
            :derived="binding.derived_address ?? binding.bound_address"
            :preview="binding.start_over"
            @started="emit('rebound')"
            @changed="emit('rebound')"
          />
          <p v-else-if="!mayRebind" class="s-muted m-0">
            Or ask a security administrator to start it over with this seed.
          </p>
        </div>
      </li>
    </ul>
  </section>
</template>

<script setup lang="ts">
import { computed } from "vue";
import StartNetworkOver from "./StartNetworkOver.vue";
import { RESTART_STEP, RESTORE_STEPS, haltedBindings, type TreasuryBinding } from "../shared/treasuryBinding";

const props = withDefaults(
  defineProps<{
    bindings: TreasuryBinding[];
    names: Record<string, string>;
    mayRebind: boolean;
    showNetwork?: boolean;
    titleId?: string;
  }>(),
  { showNetwork: true, titleId: "treasury-halt" },
);
const emit = defineEmits<{ (e: "rebound"): void }>();

const halted = computed(() => haltedBindings(props.bindings));
const nameOf = (binding: TreasuryBinding) => props.names[binding.network_id] ?? "This network";
const title = computed(() =>
  halted.value.length === 1 ? `${nameOf(halted.value[0])} is halted` : `${halted.value.length} networks are halted`,
);
</script>

<style scoped>
.binding-banner {
  border: 1px solid #6b3330;
  border-left: 3px solid #ff8a80;
  border-radius: 10px;
  background: #151c23;
  padding: 12px 16px;
  color: #e9eef4;
}
.binding-title {
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  min-height: 44px;
  font-size: 16px;
  line-height: 24px;
  font-weight: 600;
  color: #ff8a80;
}
.binding-list {
  list-style: none;
  margin: 0;
  padding: 0;
}
.binding-item {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 8px 0;
}
.binding-item + .binding-item {
  border-top: 1px solid #212b35;
}
.binding-pairs {
  margin: 0;
  display: grid;
  grid-template-columns: max-content minmax(0, 1fr);
  gap: 4px 16px;
}
.binding-pairs > div {
  display: contents;
}
.binding-pairs dt {
  color: #9aa7b4;
}
.binding-pairs dd {
  margin: 0;
  overflow-wrap: anywhere;
  font-variant-numeric: tabular-nums;
}
.binding-actions {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 4px;
}
.binding-restore summary {
  padding: 12px 0;
  line-height: 20px;
  cursor: pointer;
  color: #7fb3ff;
}
.binding-restore ol {
  margin: 0;
  padding-left: 20px;
  list-style: decimal;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.binding-command {
  display: block;
  margin-top: 4px;
  overflow-wrap: anywhere;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  color: #e9eef4;
}
@media (max-width: 639px) {
  .binding-pairs {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
