import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Read-only here: tokens are admitted through Add token, which goes to the backend.
export default {
  dataSource: "maindb",
  table: "tokens",
  resourceId: "tokens",
  label: "Tokens",
  recordLabel: (r) => `${r.name} (${r.symbol})`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    defaultSort: { columnName: "symbol", direction: "asc" },
    showFieldGroups: [
      { groupName: "Deployment", columns: ["coin_id", "blockchain_id", "name", "symbol"] },
      { groupName: "Contract", columns: ["contract_address", "type", "decimals"] },
      { groupName: "Identifiers", columns: ["id", "created_at"] },
    ],
  },
  columns: [
    {
      name: "id",
      label: "Token ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      name: "coin_id",
      label: "Asset",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "coins" },
    },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "contract_address",
      label: "Contract",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "type",
      label: "Standard",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "decimals",
      label: "Decimals",
      type: AdminForthDataTypes.INTEGER,
      showIn: { show: true, list: false },
    },
    {
      name: "name",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "symbol",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "logo_url",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "created_at",
      label: "Registered",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false, show: true },
    },
  ],
} as AdminForthResourceInput;
