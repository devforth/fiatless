<template>
  <!-- An endpoint's events: All events, or groups whose box is ticked, empty or mixed, each with its own types. -->
  <fieldset class="webhook-events">
    <legend class="sr-only">{{ label }}</legend>
    <label class="webhook-check">
      <input type="checkbox" :checked="choice.all" @change="choice = { all: !choice.all, picks: choice.picks }" />
      <span>All events</span>
    </label>
    <template v-if="!choice.all">
      <fieldset v-for="group in groups" :key="group.label" class="webhook-group">
        <legend class="sr-only">{{ group.label }}</legend>
        <label class="webhook-check font-semibold">
          <input
            type="checkbox"
            :checked="groupState(choice, group.types) === 'true'"
            :indeterminate="groupState(choice, group.types) === 'mixed'"
            @change="choice = flipGroup(choice, group.types)"
          />
          <span>{{ group.label }}<span class="sr-only">, whole group</span></span>
        </label>
        <div class="webhook-types">
          <label v-for="type in group.types" :key="type" class="webhook-check">
            <input type="checkbox" :checked="choice.picks.includes(type)" @change="choice = flipEvent(choice, type)" />
            <span class="webhook-type">{{ type }}</span>
          </label>
        </div>
      </fieldset>
    </template>
  </fieldset>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { eventGroups, flipEvent, flipGroup, groupState, type EventChoice } from "../shared/webhooks";

const props = defineProps<{ label: string; types: string[] }>();
const choice = defineModel<EventChoice>({ required: true });
const groups = computed(() => eventGroups(props.types));
</script>

<style scoped>
.webhook-events {
  min-width: 0;
  margin: 0;
  padding: 0;
  border: 0;
  display: flex;
  flex-direction: column;
  align-items: flex-start;
}
.webhook-group {
  align-self: stretch;
  min-width: 0;
  margin: 0;
  padding: 0;
  border: 0;
  display: flex;
  flex-direction: column;
  align-items: flex-start;
}
.webhook-types {
  align-self: stretch;
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(min(260px, 100%), 1fr));
  justify-items: start;
  padding-left: 30px;
}
/* A box as wide as its label, on a 44px line. */
.webhook-check {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  max-width: 100%;
  min-height: 44px;
  padding-right: 8px;
  color: #e9eef4;
  cursor: pointer;
}
.webhook-type {
  min-width: 0;
  overflow-wrap: anywhere;
}
/* The input is the 44px target; its 20px box is drawn inside, and says its state by its fill and its mark: a check, or a
   dash for part of a group. The negative margins keep the box where a 20px input would sit. */
.webhook-check input {
  appearance: none;
  display: inline-grid;
  place-content: center;
  flex: none;
  width: 44px;
  height: 44px;
  margin: 0 -12px;
  padding: 0;
  border: 0;
  background: transparent;
  cursor: pointer;
}
.webhook-check input::before {
  content: "";
  box-sizing: border-box;
  width: 20px;
  height: 20px;
  border: 1px solid #6b7785;
  border-radius: 4px;
}
.webhook-check input:checked::before {
  border-color: #e9eef4;
  background: #e9eef4 center / 14px no-repeat
    url("data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='%230B1015' stroke-width='3' stroke-linecap='round' stroke-linejoin='round'><path d='M5 12.5l4.5 4.5L19 7.5'/></svg>");
}
.webhook-check input:indeterminate::before {
  border-color: #e9eef4;
  background: #e9eef4 center / 14px no-repeat
    url("data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='%230B1015' stroke-width='3' stroke-linecap='round'><path d='M6 12h12'/></svg>");
}
.webhook-check input:focus-visible {
  outline-offset: -10px;
}
/* Forced colours: the native box, in the system's colours, mixed state included. */
@media (forced-colors: active) {
  .webhook-check input {
    appearance: auto;
    width: 20px;
    height: 20px;
    margin: 0;
  }
  .webhook-check input::before {
    display: none;
  }
}
</style>
