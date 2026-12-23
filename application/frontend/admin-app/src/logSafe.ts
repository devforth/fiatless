// C0 (a newline too: one event, one line), DEL, C1, bidi controls, U+2028/9 and lone surrogates, as the api's logs.
const DRIVES = /[\p{Cc}\p{Bidi_Control}\p{Zl}\p{Zp}\p{Cs}]/gu;

/** Text for a log line, with every character a terminal or log viewer would act on written as its \u escape. */
export const logSafe = (text: string): string =>
  text.replace(DRIVES, (found) => `\\u${found.charCodeAt(0).toString(16).padStart(4, "0")}`);

/** An error's message for a log line: a driver or the api can quote the value a request sent. */
export const reasonOf = (error: unknown): string => logSafe(error instanceof Error ? error.message : String(error));

type Log = Record<string, (...values: unknown[]) => void>;

/** AdminForth and its plugins print their own lines through these, and quote a client's or a provider's text in them. */
export function escapeLogs(loggers: readonly object[]): void {
  for (const log of loggers as Log[]) {
    for (const level of ["fatal", "error", "warn", "info", "debug", "trace"]) {
      const print = log[level].bind(log);
      log[level] = (...values) => print(...values.map((value) => (typeof value === "string" ? logSafe(value) : value)));
    }
  }
}
