-- Rule: lists the payout holds still active, per ledger account.
-- Mechanism: read only: the balance checks and the console read it.
-- Without it: a balance could be spent twice: once by the payout that holds it and once by the next.
CREATE OR REPLACE VIEW public.active_ledger_holds AS
 SELECT ledger_account_id,
    blockchain_id,
    chain_asset_id,
    amount,
    'withdrawal'::text AS hold_kind,
    id AS hold_id,
    withdrawal_id AS owner_id,
    created_at
   FROM public.withdrawal_reservations reservation
  WHERE ((status)::text = 'active'::text);

COMMENT ON VIEW public.active_ledger_holds IS
    'Rule: lists the payout holds still active, per ledger account. Mechanism: read only: the balance checks and '
    'the console read it. Without it: a balance could be spent twice: once by the payout that holds it and once by '
    'the next.';

GRANT SELECT ON TABLE public.active_ledger_holds TO fiatless_runtime;
