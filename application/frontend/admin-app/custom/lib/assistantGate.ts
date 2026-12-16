// Rendering only; the fence is the server-side gate in assistant.ts.
import { can } from "../shared/can.js";

export const ASSISTANT_DOOR = "custom:assistant.use";

export const mayAsk = (adminUser: unknown) => can(adminUser, ASSISTANT_DOOR);

type Storage = { getItem(key: string): string | null; setItem(key: string, value: string): void };

const ID = "[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}";

// DOMPurify's default profile, which the chat's markdown goes through, keeps <style>, forms, inline styles and other sites.
// srcset carries URLs past the check below; without data-af-md-vega no chart embeds, whose spec acts as the viewer.
// No button: a code block's Copy copies hidden text too. Popovers open over the page; media draws data: URLs.
// No loader either: a table's background and an SVG feImage fetch their console path with the session, no click;
// an SVG href that names another document's element, and MathML's mglyph, can load where an engine follows them.
export const CHAT_MARKUP = {
  FORBID_TAGS: [
    "style",
    "form",
    "input",
    "textarea",
    "select",
    "iframe",
    "object",
    "embed",
    "dialog",
    "button",
    "img",
    "image",
    "picture",
    "source",
    "video",
    "audio",
    "track",
    "feImage",
    "filter",
    "pattern",
    "linearGradient",
    "radialGradient",
    "textPath",
    "mpath",
    "tref",
    "altGlyph",
    "glyphRef",
    "animateColor",
    "animateMotion",
    "animateTransform",
    "mglyph",
  ],
  FORBID_ATTR: [
    "style",
    "action",
    "formaction",
    "srcset",
    "data-af-md-vega",
    "hidden",
    "popover",
    "popovertarget",
    "popovertargetaction",
    "command",
    "commandfor",
    "background",
  ],
  // Without its label too: a Copy that no longer copies would read as broken.
  ADD_FORBID_CONTENTS: ["button"],
  // Console paths without a query, and in-page anchors; a browser reads "/\host" as "//host",
  // and a query can prefill a create form (?values=). Receive's coin and network ids only choose what it shows.
  ALLOWED_URI_REGEXP: new RegExp(
    `^(?:\\/(?![/\\\\])[^?]*$|#|\\/admin\\/receive\\?(?:coin=${ID}(?:&network=${ID})?|network=${ID})$)`,
  ),
};

// A DOMPurify hook: the box the renderer leaves for a chart it no longer draws says so, as text in the answer.
export const CHART_LEFT_OUT = "Chart not shown. Ask for a table instead.";
export function noteDroppedChart(node: Node): void {
  if ((node as Element).classList?.contains("af-md-vega")) node.textContent = CHART_LEFT_OUT;
}

// The vendor's words, by their translation keys: the console calls it the assistant, and it only reads.
export const CHAT_WORDING: Record<string, string> = {
  Agent: "Assistant",
  "Agent response aborted": "Assistant response aborted",
  "Ask about your data, build charts or update records.": "Ask about payments, payouts, networks and the Home page.",
};

// The agent opens its panel on a first visit unless its store (useAgentStore.ts) already says closed.
export function closedByDefault(storage: Storage, brandName: unknown): void {
  const key = `${typeof brandName === "string" && brandName !== "" ? brandName : "adminforth"}-isChatOpen`;
  if (storage.getItem(key) === null) storage.setItem(key, "false");
}
