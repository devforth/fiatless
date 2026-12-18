// The one rule of every chart: hover or focus shows a mark's values, a click opens the list it counts, filtered to it;
// a mark with nothing behind it is no link. One Tab stop a chart, arrows move, Enter opens, Escape closes.
import { DEFAULT_QUERY, listUrl, type LedgerKind, type LedgerQuery } from "./ledgerQuery.js";

/** One mark: what a screen reader hears, the list it opens ("" when nothing is behind it) and the tooltip's last line. */
export type Mark = { label: string; href: string; hint: string };
/** One day (or week) of a chart: the tooltip's date and value lines, and its marks top to bottom (in, then out). */
export type Column = { date: string; lines: string[]; marks: Mark[] };
export type Cell = { column: number; row: number };

const PAGES: Record<LedgerKind, string> = {
  payments: "/resource/payments",
  transactions: "/resource/wallet_transactions",
  payouts: "/resource/withdrawals",
};

/** The list a mark opens: its kind, filtered to the mark's days (from to to, UTC) and whatever else narrows it. */
export function listHref(
  kind: LedgerKind,
  days: { from: string; to: string },
  filters: Partial<Pick<LedgerQuery, "network" | "status">> & { scope?: Record<string, string> } = {},
): string {
  const query: LedgerQuery = {
    ...DEFAULT_QUERY,
    ...filters,
    when: "custom",
    from: days.from,
    to: days.to,
    scope: filters.scope ?? {},
  };
  return `${PAGES[kind]}?${new URLSearchParams(listUrl(query))}`;
}

export const countText = (count: number, noun: string) => `${count} ${noun}${count === 1 ? "" : "s"}`;

/** Dollars as the console writes them: whole, never rounded up ("≈ $17,850"); under a dollar "< $1". */
export const dollars = (value: number) =>
  value > 0 && value < 1 ? "< $1" : `≈ $${Math.floor(Math.max(value, 0)).toLocaleString("en-US")}`;

/** A day's change in dollars, signed ("+$1,230", "−$95"). */
export const dollarChange = (value: number) =>
  `${value < 0 ? "−" : "+"}$${Math.round(Math.abs(value)).toLocaleString("en-US")}`;

/** Each day's count from rows of day and count, the days without a row as zero. */
export function dayCounts(days: string[], rows: { day: string; count: number }[]): number[] {
  return days.map((day) => rows.reduce((sum, row) => sum + (row.day === day ? row.count : 0), 0));
}

/** The tooltip's last line: what Enter opens, how many to a viewer who may not open them, or that there were none. */
export const hintText = (count: number, noun: string, span: "day" | "week", open = true) =>
  count > 0 ? `${open ? "Open " : ""}${countText(count, noun)}` : `No ${noun}s that ${span}`;

/** A mark a screen reader hears: its date and value, then what Enter opens, how many, or that there is nothing. */
export const markLabel = (date: string, value: string, count: number, noun: string, open = true) =>
  `${date}: ${value}${count > 0 ? `${open ? ". Open" : ","} ${countText(count, noun)}` : `, no ${noun}s`}`;

const WEEKDAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/** A day as the tooltip writes it ("Tue 15 Dec 2026"); today's is unfinished, "so far". */
export function dayText(day: string, today: string): string {
  const at = new Date(`${day}T00:00:00Z`);
  const text = `${WEEKDAYS[at.getUTCDay()]} ${at.getUTCDate()} ${MONTHS[at.getUTCMonth()]} ${at.getUTCFullYear()}`;
  return day === today ? `${text}, so far` : text;
}

/** Where a key moves: left and right along the days, up and down between in and out; null when it moves nothing. */
export function moveCell(at: Cell, key: string, columns: Column[]): Cell | null {
  const step = { ArrowLeft: -1, ArrowRight: 1 }[key];
  if (step !== undefined) {
    const column = Math.min(Math.max(at.column + step, 0), columns.length - 1);
    return { column, row: Math.min(at.row, columns[column].marks.length - 1) };
  }
  if (key === "ArrowUp" || key === "ArrowDown") {
    const rows = columns[at.column]?.marks.length ?? 1;
    return { column: at.column, row: Math.min(Math.max(at.row + (key === "ArrowUp" ? -1 : 1), 0), rows - 1) };
  }
  if (key === "Home") return { column: 0, row: at.row };
  if (key === "End") return { column: columns.length - 1, row: at.row };
  return null;
}

const shortDay = (day: string) => {
  const at = new Date(`${day}T00:00:00Z`);
  return `${at.getUTCDate()} ${MONTHS[at.getUTCMonth()]}`;
};

/**
 * A treasury chart's days: each day's holding and its change that day, the close it carried when it had none of its
 * own, and the treasury's movements that day, which its mark opens; href is null for a viewer who may not list them.
 */
export function treasuryColumns(input: {
  days: string[];
  today: string;
  shown: string[];
  changes: (string | null)[];
  carried: (string | null)[];
  counts: number[];
  href: ((day: string) => string) | null;
}): Column[] {
  return input.days.map((day, at) => {
    const date = dayText(day, input.today);
    const count = input.counts[at] ?? 0;
    const carried = input.carried[at];
    const open = input.href !== null;
    return {
      date,
      lines: [
        input.shown[at],
        ...(input.changes[at] ? [`${input.changes[at]} that day`] : []),
        ...(carried ? [`Price from ${shortDay(carried)}`] : []),
      ],
      marks: [
        {
          label: markLabel(date, input.shown[at], count, "transaction", open),
          href: count > 0 && input.href ? input.href(day) : "",
          hint: hintText(count, "transaction", "day", open),
        },
      ],
    };
  });
}

/** The days as marks of size days each, as index ranges, oldest first; the newest ends today, the oldest may be shorter. */
export function daySpans(days: string[], size: number): { from: number; to: number }[] {
  const spans: { from: number; to: number }[] = [];
  for (let end = days.length - 1; end >= 0; end -= size) spans.unshift({ from: Math.max(0, end - size + 1), to: end });
  return spans;
}

/** A chart of one series: a mark a day (or week), its value, and the list of what it counts. */
export function seriesColumns(input: {
  spans: { from: string; to: string; date: string }[];
  shown: string[];
  counts: number[];
  noun: string;
  span: "day" | "week";
  href: (from: string, to: string) => string;
}): Column[] {
  return input.spans.map((span, at) => {
    const count = input.counts[at] ?? 0;
    return {
      date: span.date,
      lines: [input.shown[at]],
      marks: [
        {
          label: markLabel(span.date, input.shown[at], count, input.noun),
          href: count > 0 ? input.href(span.from, span.to) : "",
          hint: hintText(count, input.noun, input.span),
        },
      ],
    };
  });
}

/** One side of a day of money in or out: its value as text, how many moved, how many of them have no price. */
export type FlowSide = { shown: string; count: number; unpriced: number };

type DayHref = ((day: string) => string) | null;

/**
 * In and out per day: two marks a day, in above out; each opens its own list, payments or payouts, or none (null) to a
 * viewer who may not list them.
 */
export function flowColumns(input: {
  days: string[];
  today: string;
  sides: { in: FlowSide; out: FlowSide }[];
  hrefs: { in: DayHref; out: DayHref };
}): Column[] {
  return input.days.map((day, at) => {
    const date = dayText(day, input.today);
    const { in: came, out: left } = input.sides[at];
    const without = (side: FlowSide, noun: string) =>
      side.unpriced > 0 ? [`+${countText(side.unpriced, noun)} without a price`] : [];
    const mark = (side: FlowSide, word: string, noun: string, href: DayHref): Mark => ({
      label: markLabel(date, `${word} ${side.shown}`, side.count, noun, href !== null),
      href: side.count > 0 && href ? href(day) : "",
      hint: hintText(side.count, noun, "day", href !== null),
    });
    return {
      date,
      lines: [`In ${came.shown}`, ...without(came, "payment"), `Out ${left.shown}`, ...without(left, "payout")],
      marks: [mark(came, "in", "payment", input.hrefs.in), mark(left, "out", "payout", input.hrefs.out)],
    };
  });
}

/**
 * Each row's line on one shared scale, as a share of its own first day, so a network that held still draws flat beside
 * one that moved; and what it says in words. A row that held nothing on its first day has no line.
 */
export function sparklines(series: Record<string, number[]>): Record<string, { path: string; trend: string }> {
  const shares = Object.fromEntries(
    Object.entries(series)
      .filter(([, values]) => values.length > 0 && values[0] > 0)
      .map(([key, values]) => [key, values.map((value) => value / values[0])]),
  );
  const all = Object.values(shares).flat();
  const low = Math.min(...all);
  const span = Math.max(...all) - low || 1;
  return Object.fromEntries(
    Object.entries(shares).map(([key, values]) => {
      const path = values
        .map((share, at) => {
          const x = (((at + 0.5) / values.length) * 100).toFixed(1);
          return `${at ? "L" : "M"}${x} ${(3 + (1 - (share - low) / span) * 22).toFixed(1)}`;
        })
        .join(" ");
      const change = (values[values.length - 1] - 1) * 100;
      const size = Math.abs(change).toFixed(Math.abs(change) < 10 ? 1 : 0);
      const trend =
        Number(size) === 0
          ? `no change in ${values.length} days`
          : `${change < 0 ? "down" : "up"} ${size}% in ${values.length} days`;
      return [key, { path, trend }];
    }),
  );
}

/** The tooltip beside its column: right of it, or left once past the middle so it stays inside the plot. */
export function tipPlace(column: number, count: number): { left: string; shift: string } {
  return {
    left: `${(((column + 0.5) / count) * 100).toFixed(2)}%`,
    shift: column > count * 0.55 ? "translateX(calc(-100% - 12px))" : "translateX(12px)",
  };
}
