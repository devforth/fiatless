import PostgresConnector from "@adminforth/connector-postgres";

// Node's codes for a server certificate no CA the console trusts signed.
const UNTRUSTED_CERTIFICATE = new Set([
  "UNABLE_TO_VERIFY_LEAF_SIGNATURE",
  "UNABLE_TO_GET_ISSUER_CERT",
  "UNABLE_TO_GET_ISSUER_CERT_LOCALLY",
  "SELF_SIGNED_CERT_IN_CHAIN",
  "DEPTH_ZERO_SELF_SIGNED_CERT",
]);

// node-postgres's text names no setting; this adds the one that clears the refusal.
export function describeDatabaseRefusal(error: unknown): string {
  const { code, message } = (error ?? {}) as { code?: unknown; message?: unknown };
  const cause =
    `the console cannot use the database DATABASE_URL names ` +
    `(${typeof code === "string" ? `${code}: ` : ""}${String(message ?? error)})`;
  if (typeof code === "string" && UNTRUSTED_CERTIFICATE.has(code)) {
    return `${cause}: a CA the console does not trust signed the database's certificate: add its CA bundle to DATABASE_URL as sslrootcert=<path>.`;
  }
  if (code === "28P01") {
    return `${cause}: the database refused fiatless_admin's password: correct it in DATABASE_URL.`;
  }
  if (/startup parameter/i.test(String(message))) {
    return (
      `${cause}: a pooler before the database refuses the options parameter the console turns JIT off with: ` +
      "give the role JIT off (ALTER ROLE fiatless_admin SET jit = off), then let the pooler ignore the option " +
      "(PgBouncer: ignore_startup_parameters = options), or point DATABASE_URL at PostgreSQL."
    );
  }
  return `${cause}: check DATABASE_URL's host, port and database name, and that the database is up and admits the console.`;
}

// AdminForth's discovery exits on a refused connection without naming a setting, so the console connects first.
export async function checkDatabase(databaseUrl: string): Promise<{ ssl: boolean }> {
  const connector = new PostgresConnector();
  await connector.setupClient(databaseUrl, {});
  const pool = connector.client as {
    query(sql: string): Promise<{ rows: { ssl: boolean }[] }>;
    end(): Promise<void>;
  };
  try {
    const { rows } = await pool.query("SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()");
    return { ssl: rows[0]?.ssl === true };
  } catch (error: unknown) {
    throw new Error(describeDatabaseRefusal(error));
  } finally {
    await pool.end();
  }
}
