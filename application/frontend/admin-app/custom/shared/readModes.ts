// A network read cheaply because its node's plan refused full reads (node_read_modes): one plain warning on Home and its
// network page, with the docs section and, on the page, a door to check the plan again. Shared with the server.
import { networkTitle } from "./chainHue.js";

// The docs site where docs.yml publishes it (the README links it there too).
export const DOCS_SITE = "https://devforth.github.io/fiatless";
export const PLAN_MODES_DOC = `${DOCS_SITE}/operate/connect/tron#small-plans`;

// The door that adds a network and switches its assets also asks its node's plan again.
export const CHECK_PLAN_DOOR = "custom:blockchains.configure";

export type ReadMode = {
  blockchain_id: string;
  network_name?: string | null;
  network?: string | null;
  credits_per_second: number;
  reason: string;
  check_requested_at: string | null;
};

export type ReadModeLine = { key: string; what: string; short: string; detail: string; href: string; asked: boolean };

/** What the plan leaves out and what is not credited by itself, in a few words. */
export function readModeLine(mode: ReadMode, name = networkTitle(mode.network_name, mode.network)): ReadModeLine {
  return {
    key: `read-mode:${mode.blockchain_id}`,
    what: `${name || "A network"} reads on a small node plan`,
    short: mode.reason === "daily_credits" ? "Day's credits spent" : `${mode.credits_per_second} credits/s`,
    detail: "TRX a contract sends is not credited by itself. Deposits show up to a minute later.",
    href: PLAN_MODES_DOC,
    asked: mode.check_requested_at !== null,
  };
}

/** The rows a console read carries; anything malformed is left out rather than shown. */
export function readModesOf(value: unknown): ReadMode[] {
  return (Array.isArray(value) ? value : []).filter(
    (row): row is ReadMode =>
      typeof row?.blockchain_id === "string" &&
      Number.isSafeInteger(row?.credits_per_second) &&
      typeof row?.reason === "string",
  );
}

export const checkPlanPath = (networkId: string) => `/networks/${encodeURIComponent(networkId)}/check-plan` as const;
