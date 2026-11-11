BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Dropping the key locks chain_transactions exclusively as well as the queue. Running lanes take the two in both
-- orders (a write locks its transaction, then queues it; the idle tail reads its queue, then the transactions), so
-- holding one while waiting for the other deadlocks against them: both at once, or neither and again.
DO $locks$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE public.chain_transactions, public.late_work_transactions IN ACCESS EXCLUSIVE MODE NOWAIT;
            RETURN;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE EXCEPTION 'chain_transactions or late_work_transactions stayed in use for 30 s'
                    USING ERRCODE = '55P03',
                          HINT = 'Nothing was applied. Stop the api, set the stream back to 122 (migrate force 122) '
                              || 'and run the migrate job again.';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END;
$locks$;

-- The queue's foreign key checks its transaction by the primary key alone. Keyed on (id, network), its check was
-- planned, on statistics taken while the network held one transaction, as a scan of the network's transactions
-- filtered on id, once per queued row: a burst queued in one statement went quadratic. Every writer copies the
-- network from a row keyed on the transaction and its network, and the idle tail compares the two networks.
ALTER TABLE public.late_work_transactions
    DROP CONSTRAINT fk_late_work_transactions_transaction,
    ADD CONSTRAINT fk_late_work_transactions_transaction FOREIGN KEY (chain_transaction_id)
        REFERENCES public.chain_transactions (id) ON DELETE CASCADE;

COMMIT;
