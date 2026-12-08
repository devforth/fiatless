// Stand-in for the agent plugin's chat, which AdminForth copies into the SPA at bundle time (see spa.ts): each render
// keeps how many DOMPurify profiles were set before it.
import { defineComponent, h } from "vue";
import { configured } from "./dompurify.js";

export const rendered: number[] = [];

export default defineComponent({
  name: "ChatSurface",
  props: { meta: Object, adminUser: null },
  setup() {
    rendered.push(configured.length);
    return () => h("section", { "aria-label": "Assistant" });
  },
});
