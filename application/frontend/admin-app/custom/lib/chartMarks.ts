// The one rule of every chart: hover or focus shows a mark's values, a click opens the list it counts, filtered to it;
// a mark with nothing behind it is no link. One Tab stop a chart, arrows move, Enter opens, Escape closes.
import { DEFAULT_QUERY, listUrl, timeText, type LedgerKind, type LedgerQuery } from "./ledgerQuery.js";

/** One mark: what a screen reader hears, the list it opens ("" when nothing is behind it) and the tooltip's last line. */
export type Mark = { label: string; href: string; hint: string };
/** One day (or week) of a chart: the tooltip's date and value lines, its marks top to bottom (in, then out), and how
 *  many of the drawn days or bars it covers (1 when left out). */
export type Column = { date: string; lines: string[]; marks: Mark[]; span?: number };
export type Cell = { column: number; row: number };
/** A mark's drawn columns, as index ranges, oldest first. */
export type Group = { from: number; to: number };

/** The least width a mark's target takes, as every other console control's. */
export const MARK_TARGET = 44;

/**
 * The drawn columns grouped so each mark is at least MARK_TARGET wide: one a column when they fit, else whole units (a
 * week of days, or several weekly bars) counted back from the newest; an oldest group narrower than that joins the
 * next. An unmeasured plot (width 0) keeps one a column.
 */
export function markGroups(columns: number, width: number, unit = 7): Group[] {
  const fit = Math.floor(width / MARK_TARGET);
  const size = width <= 0 || columns <= fit ? 1 : unit * Math.ceil(columns / Math.max(fit, 1) / unit);
  const groups: Group[] = [];
  for (let end = columns - 1; end >= 0; end -= size) groups.unshift({ from: Math.max(0, end - size + 1), to: end });
  if (size > 1 && groups.length > 1 && ((groups[0].to + 1) * width) / columns < MARK_TARGET) {
    groups[1].from = 0;
    groups.shift();
  }
  return groups;
}

const oneADay = (days: string[]): Group[] => days.map((_, at) => ({ from: at, to: at }));

/** How many drawn days or bars the marks cover. */
export const drawnBy = (columns: Column[]) => columns.reduce((sum, column) => sum + (column.span ?? 1), 0);

/** A mark's first and last drawn day or bar. */
export function drawnRange(columns: Column[], column: number): { first: number; last: number } {
  const first = drawnBy(columns.slice(0, column));
  return { first, last: first + (columns[column]?.span ?? 1) - 1 };
}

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

/** What a mark covers, as its lines say it. */
export type Span = "day" | "week" | "days";
const SPAN_TEXT: Record<Span, string> = { day: "that day", week: "that week", days: "those days" };

/** One day, a whole week, or some other run of days. */
export function spanOf(from: string, to: string): Span {
  const days = (Date.parse(`${to}T00:00:00Z`) - Date.parse(`${from}T00:00:00Z`)) / 864e5 + 1;
  return days === 1 ? "day" : days === 7 ? "week" : "days";
}

/** The tooltip's last line: what Enter opens, how many to a viewer who may not open them, or that there were none. */
export const hintText = (count: number, noun: string, span: Span, open = true) =>
  count > 0 ? `${open ? "Open " : ""}${countText(count, noun)}` : `No ${noun}s ${SPAN_TEXT[span]}`;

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

/** A mark's days as the tooltip writes them: one day, or its first and last ("9 – 15 Dec 2026"). */
export function spanText(from: string, to: string, today: string): string {
  return from === to
    ? dayText(to, today)
    : `${timeText({ when: "custom", from, to })}${to === today ? ", so far" : ""}`;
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
 * A treasury chart's marks, a day or a group of days each: the holding at its end and its change over them (change, from
 * the day before the first), the close that last day carried when it had none of its own, and the treasury's movements
 * then, which the mark opens; href is null for a viewer who may not list them.
 */
export function treasuryColumns(input: {
  days: string[];
  today: string;
  shown: string[];
  change: (from: number, to: number) => string | null;
  carried: (string | null)[];
  counts: number[];
  href: ((from: string, to: string) => string) | null;
  groups?: Group[];
}): Column[] {
  return (input.groups ?? oneADay(input.days)).map(({ from, to }) => {
    const [first, last] = [input.days[from], input.days[to]];
    const date = spanText(first, last, input.today);
    const span = spanOf(first, last);
    const count = input.counts.slice(from, to + 1).reduce((sum, value) => sum + value, 0);
    const change = input.change(from, to);
    const carried = input.carried[to];
    const open = input.href !== null;
    return {
      date,
      lines: [
        input.shown[to],
        ...(change ? [`${change} ${SPAN_TEXT[span]}`] : []),
        ...(carried ? [`Price from ${shortDay(carried)}`] : []),
      ],
      marks: [
        {
          label: markLabel(date, input.shown[to], count, "transaction", open),
          href: count > 0 && input.href ? input.href(first, last) : "",
          hint: hintText(count, "transaction", span, open),
        },
      ],
      span: to - from + 1,
    };
  });
}

/** The days as marks of size days each, as index ranges, oldest first; the newest ends today, the oldest may be shorter. */
export function daySpans(days: string[], size: number): { from: number; to: number }[] {
  const spans: { from: number; to: number }[] = [];
  for (let end = days.length - 1; end >= 0; end -= size) spans.unshift({ from: Math.max(0, end - size + 1), to: end });
  return spans;
}

/** A chart of one series: a mark a day, a week or more, its value, and the list of what it counts. */
export function seriesColumns(input: {
  spans: { from: string; to: string; date: string; bars: number }[];
  shown: string[];
  counts: number[];
  noun: string;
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
          hint: hintText(count, input.noun, spanOf(span.from, span.to)),
        },
      ],
      span: span.bars,
    };
  });
}

/** One side of a day of money in or out: its value as text, how many moved, how many of them have no price. */
export type FlowSide = { shown: string; count: number; unpriced: number };

type SpanHref = ((from: string, to: string) => string) | null;

/**
 * In and out per day, or per group of days: two marks each, in above out; each opens its own list, payments or payouts,
 * or none (null) to a viewer who may not list them. side sums the days from to to.
 */
export function flowColumns(input: {
  days: string[];
  today: string;
  side: (from: number, to: number) => { in: FlowSide; out: FlowSide };
  hrefs: { in: SpanHref; out: SpanHref };
  groups?: Group[];
}): Column[] {
  return (input.groups ?? oneADay(input.days)).map(({ from, to }) => {
    const [first, last] = [input.days[from], input.days[to]];
    const date = spanText(first, last, input.today);
    const span = spanOf(first, last);
    const { in: came, out: left } = input.side(from, to);
    const without = (side: FlowSide, noun: string) =>
      side.unpriced > 0 ? [`+${countText(side.unpriced, noun)} without a price`] : [];
    const mark = (side: FlowSide, word: string, noun: string, href: SpanHref): Mark => ({
      label: markLabel(date, `${word} ${side.shown}`, side.count, noun, href !== null),
      href: side.count > 0 && href ? href(first, last) : "",
      hint: hintText(side.count, noun, span, href !== null),
    });
    return {
      date,
      lines: [`In ${came.shown}`, ...without(came, "payment"), `Out ${left.shown}`, ...without(left, "payout")],
      marks: [mark(came, "in", "payment", input.hrefs.in), mark(left, "out", "payout", input.hrefs.out)],
      span: to - from + 1,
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
