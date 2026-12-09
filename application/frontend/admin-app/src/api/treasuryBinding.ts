import express from "express";
import AdminForth from "adminforth";
import { sessionCan } from "../permissions.js";
import {
  REBIND_DOOR,
  bindingsForViewer,
  parseStartOverSubmission,
  startOverDecision,
  toStartOverRequest,
  type TreasuryBinding,
} from "../../custom/shared/treasuryBinding.js";
import { send, startNetworkOver, treasuryBindings } from "./publicApi.js";
import { route } from "./route.js";

// Every viewer of balances learns a network is halted; only who may start it over reads the addresses.
export function initTreasuryBindingApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/treasury-bindings",
    key: "custom:balances.read",
    handle: async ({ req, res }) => {
      const answer = await treasuryBindings();
      if (answer.status !== 200) {
        send(res, answer);
        return;
      }
      const networks = (answer.body as { networks: TreasuryBinding[] }).networks;
      res.json({ networks: bindingsForViewer(networks, sessionCan(req.adminUser, REBIND_DOOR)) });
    },
  });

  // The backend takes the person from this audit row, by its id, and starts over only what the row records.
  route(app, admin, {
    method: "post",
    path: "/treasury-bindings/:networkId/start-over",
    key: "custom:treasury.rebind",
    parse: (req) => parseStartOverSubmission(req.params?.networkId, req.body),
    audit: (submission) => ({
      action: "treasury.start_over",
      targetType: "blockchain",
      targetId: submission.network_id,
      after: startOverDecision(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await startNetworkOver(value.network_id, toStartOverRequest(value, auditEventId))),
  });
}
