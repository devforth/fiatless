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

// Render only the persisted confirmation snapshot. In particular, do not
// derive a gap or percentage from positions in the browser: stale scanners
// intentionally freeze these values.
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
