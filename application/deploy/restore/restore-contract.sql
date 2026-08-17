-- Fiatless restore contract.
--
-- WHAT IT IS FOR
--
-- A restore that "completed" is not a restore that is correct. This query
-- reduces a database to a small, order-independent evidence set: the applied
-- schema version, the full relation inventory, and a content digest plus row
-- count for every money-state table. Run it against the source before the
-- backup and against the restored database afterwards; the two outputs must be
-- byte-identical, and `diff` says exactly which line moved when they are not.
--
-- HOW TO RUN IT (both times, identically)
--
--   PGOPTIONS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex' \
--     psql -X -A -t -q -v ON_ERROR_STOP=1 \
--     -f application/deploy/restore/restore-contract.sql "$DSN" > evidence.txt
--
-- The session settings are not decoration: a row's ::text rendering depends on
-- them, so a capture and a verify taken with different settings will differ for
-- reasons that have nothing to do with the restore.
--
-- WHAT IT DELIBERATELY DOES NOT DO
--
-- It does not claim a drill happened, and it cannot. It is the checkable half
-- of the restore contract; performing a real restore against a real backup
-- service and measuring it against a stated RPO/RTO is a human-owned mainnet
-- release gate.
-- See docs/runbooks/backup-restore-and-pitr.md.
--
-- Failure is loud by construction: a restore that is missing a money-state
-- table makes this query error with "relation ... does not exist" rather than
-- silently reporting one fewer line.
--
-- ponytail: full-table digests, O(rows). If a table grows past the point where
-- this finishes inside the restore window, replace that table's line with a
-- bounded recent-window digest plus a total row count -- not with a row count
-- alone, which cannot see edited history.

SELECT 'schema_version ' || version::text || ' dirty=' || dirty::text
  FROM public.schema_migrations

UNION ALL
SELECT 'relations ' || md5(string_agg(c.relkind::text || ':' || c.relname, ',' ORDER BY c.relkind, c.relname))
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND c.relkind IN ('r', 'v', 'm', 'p', 'S')

UNION ALL
-- Every ordinary table in `public`, enumerated from the catalog rather than
-- listed by hand. The hand-written list covered 14 tables out of 83 while the
-- header claimed "every money-state table" — a restore could have lost every
-- sweep, intent and UTXO row and still diffed clean. A list cannot keep that
-- promise across a migration; the catalog can.
--
-- query_to_xml runs the digest against each table in turn. Casting the whole
-- row to text is what makes the digest content-sensitive rather than
-- count-sensitive, which is the point: a partial WAL replay returns the right
-- row count with the wrong contents.
SELECT 'table ' || covered.relname ||
       ' rows=' || covered.row_count::text ||
       ' digest=' || covered.digest
  FROM (
      SELECT c.relname,
             (xpath('/row/c/text()', query_to_xml(
                 format('SELECT count(*) AS c FROM public.%I', c.relname),
                 false, true, '')))[1]::text::bigint AS row_count,
             COALESCE((xpath('/row/d/text()', query_to_xml(
                 format('SELECT md5(string_agg(t::text, '''' ORDER BY t::text)) AS d FROM public.%I AS t', c.relname),
                 false, true, '')))[1]::text, 'empty') AS digest
        FROM pg_class AS c
        JOIN pg_namespace AS n ON n.oid = c.relnamespace
       WHERE n.nspname = 'public'
         AND c.relkind = 'r'
         -- Reported separately, above, as the schema version line.
         AND c.relname <> 'schema_migrations'
  ) AS covered
 ORDER BY 1;
