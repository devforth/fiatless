export const SESSION_EVIDENCE_KEY = "fiatless.console.session";

export type SessionEvidence = { iat: number; exp: number };

/** Only retain the server-issued timestamps, never the token or account data. */
export function sessionEvidence(value: unknown): SessionEvidence | null {
  if (!value || typeof value !== "object") return null;
  const { iat, exp } = value as Partial<SessionEvidence>;
  if (
    typeof iat !== "number" ||
    typeof exp !== "number" ||
    !Number.isSafeInteger(iat) ||
    !Number.isSafeInteger(exp) ||
    iat <= 0 ||
    exp <= iat ||
    exp > 8_640_000_000_000
  )
    return null;
  return { iat, exp };
}

/** A missing or revoked session is not evidence that its time limit elapsed. */
export function expiredSession(serialized: string | null, now = Date.now()): SessionEvidence | null {
  try {
    const evidence = sessionEvidence(JSON.parse(serialized || "null"));
    return evidence && evidence.exp * 1000 <= now ? evidence : null;
  } catch {
    return null;
  }
}
