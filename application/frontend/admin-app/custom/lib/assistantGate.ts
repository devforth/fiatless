// Rendering only; the fence is the server-side gate in assistant.ts.
import { can } from "../shared/can.js";

export const ASSISTANT_DOOR = "custom:assistant.use";

export const mayAsk = (adminUser: unknown) => can(adminUser, ASSISTANT_DOOR);

type Storage = { getItem(key: string): string | null; setItem(key: string, value: string): void };

// The vendor's words, by their translation keys: the console calls it the assistant, and it only reads.
export const CHAT_WORDING: Record<string, string> = {
  Agent: "Assistant",
  "Agent response aborted": "Assistant response aborted",
  "Ask about your data, build charts or update records.": "Ask about payments, payouts, networks and the Home page.",
  "The agent paused": "The assistant paused",
  "This task did not fit into one reply. Continue to let the agent do the rest.":
    "This question did not fit into one answer. Continue to let the assistant finish it.",
};

// The agent opens its panel on a first visit unless its store (useAgentStore.ts) already says closed.
export function closedByDefault(storage: Storage, brandName: unknown): void {
  const key = `${typeof brandName === "string" && brandName !== "" ? brandName : "adminforth"}-isChatOpen`;
  if (storage.getItem(key) === null) storage.setItem(key, "false");
}
