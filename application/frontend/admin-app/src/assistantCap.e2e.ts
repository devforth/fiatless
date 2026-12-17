// Run by TestTheAssistantCapAdmitsOneOfTenQuestionsSentAtOnce (backend internal/schemarules) against a real schema as
// fiatless_admin: an asker one question short of the day's cap sends ten at once through the gate index.ts installs.
// Outside the npm test glob: it needs that database.
import { randomUUID } from "node:crypto";
import { DAILY_TURN_CAP } from "./assistant.js";

const { admin } = await import("./index.js");
(admin.config.dataSources[0] as { url: string }).url = process.env.CONSOLE_DATABASE_URL!;
await admin.discoverDatabases();

const ASKER = "asker@example.com";
const sql = admin.resource("audit_events").dataConnector.client as {
  query(text: string, values?: unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
};
// The day so far, as the gate writes its rows: one question short of the cap.
await sql.query(
  `INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata)
   SELECT gen_random_uuid(), 'admin_user', $1, 'admin_console.assistant.ask', 'assistant_session', gen_random_uuid()::text,
          '{}'
     FROM generate_series(1, $2::int)`,
  [ASKER, DAILY_TURN_CAP - 1],
);

// The last adminUserAuthorize hook, as installAssistant leaves it; each question from its own session of the asker.
const gate = (admin.config.auth?.adminUserAuthorize as unknown as ((context: unknown) => Promise<unknown>)[]).at(-1)!;
const ask = () =>
  gate({
    adminUser: {
      pk: "a5c1e700-0000-4000-8000-000000000001",
      dbUser: { id: "a5c1e700-0000-4000-8000-000000000001", email: ASKER, role: "security_admin" },
      permissions: ["*"],
    },
    extra: { requestUrl: "/admin/adminapi/v1/agent/response", body: { sessionId: randomUUID(), message: "why?" } },
  });
const answers = await Promise.all(Array.from({ length: 10 }, ask));

console.log("ASSISTANT_CAP_RESULT " + JSON.stringify({ cap: DAILY_TURN_CAP, asker: ASKER, answers }));
process.exit(0);
