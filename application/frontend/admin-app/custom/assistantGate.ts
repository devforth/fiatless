// Rendering only; the fence is the server-side gate in assistant.ts.
import { can } from "./can.js";

export const ASSISTANT_DOOR = "custom:assistant.use";

export const mayAsk = (adminUser: unknown) => can(adminUser, ASSISTANT_DOOR);

type Storage = { getItem(key: string): string | null; setItem(key: string, value: string): void };

// The agent opens its panel on a first visit unless its store (useAgentStore.ts) already says closed.
export function closedByDefault(storage: Storage, brandName: unknown): void {
  const key = `${typeof brandName === "string" && brandName !== "" ? brandName : "adminforth"}-isChatOpen`;
  if (storage.getItem(key) === null) storage.setItem(key, "false");
}
