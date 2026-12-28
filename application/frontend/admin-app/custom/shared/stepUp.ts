// A change to what holds money back asks for a fresh second-factor code even inside a signed-in session: the server
// (src/stepUp.ts) refuses it without one, and the page asks in the two-factor plugin's own dialog, then sends it again.

/** The request header that carries the plugin's confirmation, as JSON: {"mode":"totp","result":"123456"}. */
export const STEP_UP_HEADER = "X-Step-Up";

/** A console route's refusal code, with status 428. */
export const STEP_UP_REQUIRED = "step_up_required";

/** The words of every step-up refusal; an AdminForth write answers them as its error. */
export const STEP_UP_PROMPT = "Enter the code from your authenticator app to confirm this change.";

type Modal = {
  get2FaConfirmationResult(
    title?: string,
    verifying?: (code: string) => Promise<boolean> | boolean,
    content?: { items?: string[] },
  ): Promise<{ mode?: string; result?: unknown }>;
};

/** Sends a change; when it is asked for a fresh code, asks in the dialog and sends it again with each code typed until
 *  one is taken. Cancelling the dialog, or a page without it, answers the refusal. The dialog lists what, a sentence of
 *  what the change does, under "You are approving". */
export async function withStepUp<R>(
  send: (headers: Record<string, string>) => Promise<R>,
  asked: (reply: R) => boolean,
  modal: Modal | undefined = (globalThis as { adminforthTwoFaModal?: Modal }).adminforthTwoFaModal,
  what?: string,
): Promise<R> {
  let reply = await send({});
  if (!asked(reply) || !modal) return reply;
  // The two-factor dialog is an ordinary element: a modal one would cover it and keep the code from being typed.
  globalThis.document?.querySelector<HTMLDialogElement>("dialog[open]")?.close();
  try {
    // The dialog stays open while the server refuses the code, and says so.
    const verify = async (code: string) => {
      reply = await send({ [STEP_UP_HEADER]: JSON.stringify({ mode: "totp", result: code }) });
      return !asked(reply);
    };
    await modal.get2FaConfirmationResult(undefined, verify, what ? { items: [what] } : undefined);
  } catch {
    // Cancelled: the last refusal stands.
  }
  return reply;
}
