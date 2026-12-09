<template>
  <!-- A toggletip: hover, focus or a tap shows the note; Esc or a tap elsewhere hides it. The button reads it as its description. -->
  <span class="note-mark">
    <button
      type="button"
      class="note-mark-button"
      :aria-label="label"
      :aria-describedby="id"
      :popovertarget="id"
      popovertargetaction="show"
      :interestfor="id"
    >
      <svg
        width="18"
        height="18"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        stroke-width="2"
        stroke-linecap="round"
        stroke-linejoin="round"
        aria-hidden="true"
      >
        <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM12 11v5.5M12 7.5v.2" />
      </svg>
    </button>
    <span :id="id" popover="auto" role="tooltip" class="note-mark-tip">{{ text }}</span>
  </span>
</template>

<script setup lang="ts">
import { useId } from "vue";

defineProps<{ text: string; label: string }>();
const id = useId();
</script>

<style scoped>
.note-mark {
  display: inline-flex;
  vertical-align: middle;
}
/* A 44 px target around an 18 px mark: the figure's line keeps its height. */
.note-mark-button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 44px;
  height: 44px;
  margin: -10px -12px -10px 0;
  padding: 0;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: #9aa7b4;
  cursor: pointer;
}
.note-mark-button:hover,
.note-mark-button:focus-visible {
  color: #e9eef4;
}
.note-mark-tip {
  max-width: min(280px, calc(100vw - 32px));
  box-sizing: border-box;
  padding: 8px 12px;
  border: 1px solid #2c3742;
  border-radius: 8px;
  background: #1c242d;
  color: #e9eef4;
  font-size: 14px;
  line-height: 20px;
  font-weight: 400;
  letter-spacing: normal;
  white-space: normal;
  text-align: left;
}
/* Under its mark where anchors work; elsewhere the browser centres it. */
@supports (position-area: block-end) {
  .note-mark-tip {
    position-area: block-end span-inline-end;
    position-try-fallbacks: flip-block, flip-inline;
    inset: auto;
    margin: 4px 0 0;
  }
}
</style>
