// Rendering only; the fence is the server-side gate in assistant.ts.
import { can } from "./can.js";

export const ASSISTANT_DOOR = "custom:assistant.use";

export const mayAsk = (adminUser: unknown) => can(adminUser, ASSISTANT_DOOR);

type Storage = { getItem(key: string): string | null; setItem(key: string, value: string): void };

// DOMPurify's default profile, which the chat's markdown goes through, keeps <style>, forms, inline styles and other sites.
export const CHAT_MARKUP = {
  FORBID_TAGS: ["style", "form", "input", "textarea", "select", "iframe", "object", "embed", "dialog"],
  FORBID_ATTR: ["style", "action", "formaction"],
  // Console paths without a query, and in-page anchors; a browser reads "/\host" as "//host",
  // and a query can prefill a create form (?values=).
  ALLOWED_URI_REGEXP: /^(?:\/(?![/\\])[^?]*$|#)/,
};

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
