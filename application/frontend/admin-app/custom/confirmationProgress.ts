export type ConfirmationRecord = Record<string, unknown>;

export interface ConfirmationProgress {
  headline: string;
  remaining: string | null;
  percent: string | null;
  stale: boolean;
}

function exactString(value: unknown): string | null {
  if (value === null || value === undefined || value === "") {
    return null;
  }
  return String(value);
}

function phaseLabel(value: unknown): string | null {
  const phase = exactString(value);
  if (!phase) {
    return null;
  }
  const words = phase.replaceAll("_", " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
}

// Only the persisted snapshot: a stale scanner freezes positions, so progress is never derived from them here.
export function formatConfirmationProgress(record: ConfirmationRecord): ConfirmationProgress {
  const stale = record.scanner_stale === true || record.scanner_stale === "true";
  if (record.confirmation_mode === "count") {
    const current = exactString(record.current_confirmation_count) ?? "-";
    const required = exactString(record.required_confirmation_count) ?? "-";
    const remaining = exactString(record.remaining_confirmation_count);
    const percent = exactString(record.progress_percent);
    return {
      headline: `${current} / ${required}`,
      remaining: remaining === null ? null : `${remaining} remaining`,
      percent: percent === null ? null : `${percent}%`,
      stale,
    };
  }

  const current = phaseLabel(record.current_phase);
  const target = phaseLabel(record.target_phase);
  return {
    headline: current && target ? `${current} → ${target}` : current ?? target ?? "Phase unavailable",
    remaining: null,
    percent: null,
    stale,
  };
}

export type Step = { label: string; state: "done" | "now" | "todo" };

/** A movement's state as the S screens draw it (CONFIRMATION COUNTS). */
export type ConfirmationMark = {
  word: string;
  tone: "ok" | "good" | "bad" | "warn";
  icon: "clock" | "check" | "failed" | "warning";
  /** "2/6" after the word in a list: a confirming row of a counting network only. */
  count: string;
  /** "2 of 6" beside the drawer's status: an unsettled row of a counting network only. */
  progress: string;
  /** The Confirmations fact: "2 of 6", "6 of 6", "Not validated", "Finalized"; "" when the rule is missing. */
  confirmations: string;
  steps: Step[];
};

const STEP_LABELS = ["Seen", "Confirming", "Confirmed"] as const;
const steps = (now: number): Step[] =>
  STEP_LABELS.map((label, at) => ({ label, state: at < now ? "done" : at === now ? "now" : "todo" }));

const MARKS: Record<string, Pick<ConfirmationMark, "word" | "tone" | "icon"> & { step: number }> = {
  detected: { word: "Pending", tone: "ok", icon: "clock", step: 0 },
  confirming: { word: "Confirming", tone: "ok", icon: "clock", step: 1 },
  confirmed: { word: "Confirmed", tone: "good", icon: "check", step: 3 },
  reverted: { word: "Reverted", tone: "bad", icon: "failed", step: -1 },
};

// A count is shown only from a whole rule: a positive required count and a current one.
function counted(record: ConfirmationRecord): { current: string; required: string } | null {
  const current = exactString(record.current_confirmation_count);
  const required = exactString(record.required_confirmation_count);
  if (current === null || !/^\d+$/.test(current) || required === null || !/^[1-9]\d*$/.test(required)) return null;
  return { current, required };
}

export function confirmationMark(record: ConfirmationRecord): ConfirmationMark {
  const state = typeof record.state === "string" ? record.state : "";
  const known = MARKS[state];
  const settled = state === "confirmed" || state === "reverted";
  const stale = !settled && (record.scanner_stale === true || record.scanner_stale === "true");
  const countMode = record.confirmation_mode === "count";
  const rule = countMode ? counted(record) : null;
  const required = countMode ? exactString(record.required_confirmation_count) : null;
  const target = countMode ? null : phaseLabel(record.target_phase);

  let confirmations = "";
  if (state === "confirmed") confirmations = countMode ? (required && /^[1-9]\d*$/.test(required) ? `${required} of ${required}` : "") : target ?? "";
  else if (state !== "reverted") confirmations = rule ? `${rule.current} of ${rule.required}` : target ? `Not ${target.toLowerCase()}` : "";

  const inFlight = state === "detected" || state === "confirming";
  return {
    ...(stale && inFlight ? { word: "Stalled", tone: "warn" as const, icon: "warning" as const } : known ?? { word: state || "—", tone: "ok" as const, icon: "clock" as const }),
    count: state === "confirming" && !stale && rule ? `${rule.current}/${rule.required}` : "",
    progress: inFlight && !stale && rule ? `${rule.current} of ${rule.required}` : "",
    confirmations,
    steps: known && known.step >= 0 ? steps(known.step) : [],
  };
}

/** A list's status cell: "Confirming 2/6"; a settled row carries no numbers. */
export function listStatus(mark: ConfirmationMark): string {
  return mark.count ? `${mark.word} ${mark.count}` : mark.word;
}
