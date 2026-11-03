// Run by TestTheConsoleTrustsADatabaseCAOnlyWhenItIsNamed (backend internal/config) against a PostgreSQL whose
// certificate a private CA signed. Outside the npm test glob on purpose: it needs that database.
import { checkDatabase } from "./databasePreflight.js";
import { readAdminRuntimeConfig } from "./runtimeAdmission.js";

const { databaseUrl } = readAdminRuntimeConfig({
  MODE: "mainnet",
  DATABASE_URL: process.env.CONSOLE_DATABASE_URL,
  ADMINFORTH_SECRET: process.env.ADMINFORTH_SECRET,
});
// The console's own startup check, through the connector AdminForth sets up from the data source's url.
try {
  const { ssl } = await checkDatabase(databaseUrl);
  console.log(`DATABASE_CA_RESULT connected ssl=${ssl}`);
} catch (error: unknown) {
  console.log(`DATABASE_CA_RESULT refused ${error instanceof Error ? error.message : String(error)}`);
}
