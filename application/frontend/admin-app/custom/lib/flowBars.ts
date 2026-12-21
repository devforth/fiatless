// The S in-and-out chart: a bar per day, payments above one line and payouts below it on one scale, and its sentence.
import { addExactDecimals, isPositiveExactDecimal } from "../shared/exactDecimal.js";

export const FLOW_WIDTH = 1000;
export const FLOW_HEIGHT = 184;
const TOP = 24;
const BOTTOM = FLOW_HEIGHT - 24;

/** One day's confirmed payments in and payouts out, exact, in the chart's unit; in dollars, those with no price apart. */
export type FlowPoint = {
  in: string;
  out: string;
  payments: number;
  payouts: number;
  inUnpriced: number;
  outUnpriced: number;
};
/** open: the unfinished day's bars, drawn outlined; top and bottom: the largest day in and out, the scale's ends. */
export type FlowChart = {
  inBars: string;
  outBars: string;
  open: string;
  base: number;
  top: number;
  bottom: number;
  label: string;
};

/** A row of GET /admin/api/networks/:id/flow: one asset's day, its dollars at each one's own rate. */
export type FlowRow = {
  day: string;
  chain_asset_id: string;
  symbol: string;
  in_amount: string;
  payments: number;
  in_usd: string;
  payments_unpriced: number;
  out_amount: string;
  payouts: number;
  out_usd: string;
  payouts_unpriced: number;
};

/** Every UTC day from `from` to `to`, oldest first. */
export function flowDays(from: string, to: string): string[] {
  const days: string[] = [];
  for (
    let at = Date.parse(`${from}T00:00:00Z`);
    at <= Date.parse(`${to}T00:00:00Z`) && days.length < 400;
    at += 86_400_000
  ) {
    days.push(new Date(at).toISOString().slice(0, 10));
  }
  return days;
}

/** Several days' points as one: what moved in them all, exactly. */
export function sumPoints(points: FlowPoint[]): FlowPoint {
  return points.reduce(
    (sum, point) => ({
      in: addExactDecimals(sum.in, point.in),
      out: addExactDecimals(sum.out, point.out),
      payments: sum.payments + point.payments,
      payouts: sum.payouts + point.payouts,
      inUnpriced: sum.inUnpriced + point.inUnpriced,
      outUnpriced: sum.outUnpriced + point.outUnpriced,
    }),
    { in: "0", out: "0", payments: 0, payouts: 0, inUnpriced: 0, outUnpriced: 0 },
  );
}

/**
 * Each day's point: one asset's exact amounts, or (asset null) every asset's dollars at each payment's and payout's own
 * rate, those without one counted apart and never valued at today's price; a day with nothing is zero.
 */
export function flowPoints(rows: FlowRow[], days: string[], asset: string | null): FlowPoint[] {
  return days.map((day) =>
    rows
      .filter((row) => row.day === day && (asset === null || row.chain_asset_id === asset))
      .reduce(
        (point, row) => ({
          in: addExactDecimals(point.in, asset === null ? row.in_usd : row.in_amount),
          out: addExactDecimals(point.out, asset === null ? row.out_usd : row.out_amount),
          payments: point.payments + row.payments,
          payouts: point.payouts + row.payouts,
          inUnpriced: point.inUnpriced + (asset === null ? row.payments_unpriced : 0),
          outUnpriced: point.outUnpriced + (asset === null ? row.payouts_unpriced : 0),
        }),
        { in: "0", out: "0", payments: 0, payouts: 0, inUnpriced: 0, outUnpriced: 0 },
      ),
  );
}

const dayText = (day: string, withYear: boolean) =>
  new Intl.DateTimeFormat("en-GB", {
    day: "numeric",
    month: "long",
    ...(withYear ? { year: "numeric" } : {}),
    timeZone: "UTC",
  }).format(new Date(`${day}T00:00:00Z`));

const round = (value: number) => Number(value.toFixed(2));

// The side's total, how many moved and its largest day; the first day of a tie.
function side(
  points: FlowPoint[],
  days: string[],
  pick: "in" | "out",
  unit: (exact: string) => string,
  noun: [string, string],
): string {
  const count = points.reduce((sum, point) => sum + (pick === "in" ? point.payments : point.payouts), 0);
  const unpriced = points.reduce((sum, point) => sum + (pick === "in" ? point.inUnpriced : point.outUnpriced), 0);
  const total = points.reduce((sum, point) => addExactDecimals(sum, point[pick]), "0");
  const without = unpriced ? `, ${unpriced} of them without a price` : "";
  if (!isPositiveExactDecimal(total))
    return count ? `${count} ${count === 1 ? noun[0] : noun[1]}${without}` : "nothing";
  let top = 0;
  points.forEach((point, at) => {
    if (Number(point[pick]) > Number(points[top][pick])) top = at;
  });
  return `${unit(total)} in ${count} ${count === 1 ? noun[0] : noun[1]}${without}, the largest ${unit(points[top][pick])} on ${dayText(days[top], false)}`;
}

/** null when nothing moved: there is nothing to draw. */
export function flowChart(
  points: FlowPoint[],
  days: string[],
  unit: (exact: string) => string,
  today = "",
): FlowChart | null {
  if (points.length === 0 || points.length !== days.length) return null;
  const ins = points.map((point) => Math.max(Number(point.in), 0));
  const outs = points.map((point) => Math.max(Number(point.out), 0));
  if (ins.some((value) => !Number.isFinite(value)) || outs.some((value) => !Number.isFinite(value))) return null;
  const highest = Math.max(...ins);
  const deepest = Math.max(...outs);
  if (highest + deepest === 0) return null;
  const scale = (BOTTOM - TOP) / (highest + deepest);
  const base = round(TOP + highest * scale);
  const slot = FLOW_WIDTH / points.length;
  const width = round(Math.min(20, slot * 0.6));
  // Today is unfinished: its bars are drawn apart, outlined.
  const open = days[days.length - 1] === today ? days.length - 1 : -1;
  const bars = (values: number[], down: boolean, only: (at: number) => boolean) =>
    values
      .map((value, at) => {
        if (value <= 0 || !only(at)) return "";
        const x = round(at * slot + (slot - width) / 2);
        return `M${x} ${base} h${width} v${round((down ? 1 : -1) * value * scale)} h-${width} Z`;
      })
      .filter(Boolean)
      .join(" ");
  const closed = (at: number) => at !== open;
  const span =
    days.length === 1
      ? dayText(days[0], true)
      : `${dayText(days[0], false)} to ${dayText(days[days.length - 1], true)}`;
  const label =
    `Bars for each day, ${span}: confirmed payments above the line, payouts below it. ` +
    `In: ${side(points, days, "in", unit, ["payment", "payments"])}. Out: ${side(points, days, "out", unit, ["payout", "payouts"])}.`;
  return {
    inBars: bars(ins, false, closed),
    outBars: bars(outs, true, closed),
    open: [bars(ins, false, (at) => at === open), bars(outs, true, (at) => at === open)].filter(Boolean).join(" "),
    base,
    top: highest,
    bottom: deepest,
    label,
  };
}
