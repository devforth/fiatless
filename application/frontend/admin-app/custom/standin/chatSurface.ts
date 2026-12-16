// Stand-in for the agent plugin's chat, which AdminForth copies into the SPA at bundle time (see spa.ts): it counts
// its renders.
import { defineComponent, h } from "vue";

export let rendered = 0;

export default defineComponent({
  name: "ChatSurface",
  props: { meta: Object, adminUser: null },
  setup() {
    rendered += 1;
    return () => h("section", { "aria-label": "Assistant" });
  },
});
