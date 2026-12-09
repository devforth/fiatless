// The S sign-in: AdminForth's LoginView and the two-factor plugin's pages, re-worded and framed (LoginMode.vue, SignInCode.vue).
import type { SessionEvidence } from "./sessionEvidence.js";

// The plugin's two second-step pages (two-factors-auth: confirm a code, or set one up first).
export const CODE_STEP_PATHS = ["/confirm2fa", "/setup2fa"];

const UNITS: Record<string, string> = { m: "minute", h: "hour", d: "day" };

/** rememberMeDuration ("12h") in words; the console's own length when it is unreadable. */
export function readableDuration(duration: string | undefined): string {
  const match = /^(\d+)([mhd])$/.exec(duration ?? "");
  if (!match) return "12 hours";
  const count = Number(match[1]);
  return `${count} ${UNITS[match[2]]}${count === 1 ? "" : "s"}`;
}

/** The vendor's own words (their i18n keys) and the S words that replace them. */
export function signInMessages(rememberMeDuration: string | undefined): Record<string, string> {
  return {
    "Your password": "Password",
    "Remember me": `Stay signed in for ${readableDuration(rememberMeDuration)}`,
    "Login to your account": "Continue",
    "Authenticator code": "Code",
    "Back to login": "Back",
    // twoFactor.ts gives a first sign-in five minutes to scan (totpSetupValidityPeriod).
    "Scan the QR code with your authenticator app": "Scan it within 5 minutes",
    "Or enter the key manually": "Key",
    "Enter the 6-digit code from the app": "Code",
  };
}

/** Only a session that ran its course: a logout or a revocation is not evidence (sessionEvidence.ts). */
export function sessionEndedLine(evidence: SessionEvidence | null): string {
  if (!evidence) return "";
  const hours = (evidence.exp - evidence.iat) / 3600;
  return Number.isInteger(hours) ? `Session ended after ${hours} hour${hours === 1 ? "" : "s"}` : "Session ended";
}

export type StepDot = { label: string; state: "done" | "now" | "todo"; sr: string };
const STEPS = ["Password", "Code"];
const WORDS = { done: "done", now: "now", todo: "to do" };

/** Password, then the code, as dots. */
export function stepDots(current: 1 | 2): StepDot[] {
  return STEPS.map((label, index) => {
    const state = index + 1 < current ? "done" : index + 1 === current ? "now" : "todo";
    return { label, state, sr: `Step ${index + 1} of ${STEPS.length}, ${WORDS[state]}: ${label}` };
  });
}
