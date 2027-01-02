-- Rule: lists what already paid a payout, or still may: a treasury incident's transaction with a transfer left for it,
--   or that a reorg took and may land again, or that landed again with no transfer left for it, nor one for every equal
--   payout once confirmed on it, while what one of those signed may still pay, unless an operator released the payout
--   past it. Nobody can in that last case, nor while that transaction, an ended payout's own or one a payout was
--   confirmed on, is not confirmed and what that payout signed may still pay, or on EVM the transaction itself may,
--   until another one holds its nonce. And, without an incident, an equal failed payout whose own bytes, or another
--   spend of its Bitcoin coins, paid after all, or whose bytes still may: nobody releases it while they may.
-- Mechanism: read only: the claims, the signing check, the operator doors and the console's payout page read it.
-- Without it: a payout another transfer paid, or a failed one still can, could be sent again.
CREATE OR REPLACE FUNCTION public.payout_held_by(p_withdrawal_id uuid) RETURNS TABLE(incident_id uuid, chain_transaction_id uuid, tx_hash text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    -- DISTINCT: a transaction may pay the destination its amount twice.
    SELECT DISTINCT incident.id,
           CASE WHEN landed.state = 'confirmed' AND NOT again.unpaid OR NOT signed.may_pay
                THEN incident.chain_transaction_id END,
           -- It did not pay them all: what may still pay is what an equal payout confirmed on it signed.
           COALESCE(CASE WHEN again.unpaid AND signed.may_pay THEN (
               SELECT own.tx_hash
                 FROM (SELECT withdrawal_id, tx_hash FROM public.signed_transaction_intents
                        WHERE withdrawal_id = ANY (equal.payouts) OFFSET 0) AS own
                ORDER BY public.ended_payout_may_land(own.withdrawal_id) DESC, own.tx_hash
                LIMIT 1) END, landed.tx_hash)
      FROM public.withdrawals AS withdrawal
     -- From the payout, each step by key alone (OFFSET 0): asked of every incident, thousands of held payouts beside
     -- as many incidents took the claim past its deadline.
     -- shortcut: reads every past credit at a shared address (35 s for 2,500 held payouts to one that took 100,000);
     -- add the amount to idx_chain_effects_asset_address when an address holds several times that.
     CROSS JOIN LATERAL (
           SELECT event_id FROM public.chain_effects
            WHERE chain_asset_id = withdrawal.chain_asset_id AND amount = withdrawal.amount
              AND address IN (withdrawal.destination_address, lower(withdrawal.destination_address))
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT chain_transaction_id FROM public.chain_events WHERE id = credit.event_id OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT id, chain_transaction_id, kind FROM public.treasury_incidents
            WHERE chain_transaction_id = event.chain_transaction_id
              AND chain_asset_id = withdrawal.chain_asset_id AND blockchain_id = withdrawal.blockchain_id
              AND kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed', 'confirmed_payout_failed')
              AND NOT paid_no_payout
           OFFSET 0) AS incident
      JOIN public.chain_transactions AS landed ON landed.id = incident.chain_transaction_id
     -- One payment by hand may settle many payouts: these are for the same coin, amount and address as this one.
     CROSS JOIN LATERAL (
           SELECT ARRAY(SELECT id FROM public.withdrawals
                         WHERE chain_transaction_id = landed.id AND chain_asset_id = withdrawal.chain_asset_id
                           AND amount = withdrawal.amount
                           AND lower(destination_address) = lower(withdrawal.destination_address)) AS payouts
           OFFSET 0) AS equal
     -- Landed again, it may fail or skip a transfer: it answers for as many equal payouts, ended ones too, as it shows
     -- transfers. With one left for this payout it is itself what a person is asked about.
     CROSS JOIN LATERAL (
           SELECT landed.state = 'confirmed' AND cardinality(equal.payouts)
                  > public.withdrawal_transfer_count(equal.payouts[1], landed.id)
                  AND NOT public.transaction_pays_payout(withdrawal.id, landed.id) AS unpaid) AS again
     CROSS JOIN LATERAL (
           -- Another version of it, in a block and not confirmed, may pay too.
           -- So may the payment a reorg took, until it confirms again or another transaction holds its EVM nonce.
           SELECT EXISTS (
                     SELECT 1 FROM (SELECT withdrawal_id FROM public.signed_transaction_intents
                                     WHERE blockchain_id = landed.blockchain_id AND tx_hash = landed.tx_hash
                                    UNION ALL
                                    -- Or that payout was confirmed on it: with it gone, what the payout signed may
                                    -- pay. Once it is confirmed again, only an equal payout's can pay this debt.
                                    SELECT id FROM public.withdrawals
                                     WHERE chain_transaction_id = landed.id
                                       AND (landed.state <> 'confirmed' OR id = ANY (equal.payouts))
                                    OFFSET 0) AS signer
                      WHERE public.ended_payout_may_land(signer.withdrawal_id)
                         OR landed.state <> 'confirmed' AND landed.metadata ->> 'nonce' IS NOT NULL
                            AND NOT public.evm_payout_nonce_consumed_elsewhere(landed.blockchain_id,
                                landed.sender_address, (landed.metadata ->> 'nonce')::numeric, landed.tx_hash)
                         OR EXISTS (
                            -- The first at or after its unique key, as in ended_payout_may_land.
                            SELECT 1
                              FROM (SELECT blockchain_id, tx_hash FROM public.signed_transaction_intents
                                     WHERE withdrawal_id = signer.withdrawal_id OFFSET 0) AS version
                             CROSS JOIN LATERAL (
                                   SELECT blockchain_id, tx_hash, state FROM public.chain_transactions AS nearest
                                    WHERE (nearest.blockchain_id, nearest.tx_hash) >= (version.blockchain_id, version.tx_hash)
                                    ORDER BY nearest.blockchain_id, nearest.tx_hash
                                    LIMIT 1) AS own
                             WHERE own.blockchain_id = version.blockchain_id AND own.tx_hash = version.tx_hash
                               AND own.state IN ('detected', 'confirming'))) AS may_pay) AS signed
     WHERE withdrawal.id = p_withdrawal_id AND withdrawal.kind = 'payout'
       -- The payment it is confirmed on is no other transfer.
       AND landed.id IS DISTINCT FROM withdrawal.chain_transaction_id
       -- Nobody answers for a failed landing, so once it can land no more it holds nothing.
       AND (landed.state <> 'confirmed' AND incident.kind <> 'confirmed_payout_failed' OR
            (landed.state <> 'confirmed' OR again.unpaid) AND signed.may_pay OR
            public.transaction_pays_payout(withdrawal.id, incident.chain_transaction_id))
       AND NOT EXISTS (
           SELECT 1 FROM public.repeated_payout_releases AS released
            WHERE released.withdrawal_id = withdrawal.id
              AND released.chain_transaction_id = incident.chain_transaction_id)
    UNION
    -- An equal failed payout: what it signed holds this one until it can land no more or the chain holds its failure.
    -- In no block, or in one not confirmed, nobody releases it; confirmed and paid, a person answers as for an incident.
    SELECT incident.id, CASE WHEN landed.state = 'confirmed' THEN landed.id END, own.tx_hash
      FROM public.withdrawals AS withdrawal
     -- By idx_withdrawals_failed (OFFSET 0): the equal ones alone. The kind is asked outside: inside, statistics from
     -- before the rows called every index of payouts one row long, and each held payout read them all.
     CROSS JOIN LATERAL (
           SELECT id, kind FROM public.withdrawals
            WHERE blockchain_id = withdrawal.blockchain_id AND chain_asset_id = withdrawal.chain_asset_id
              AND amount = withdrawal.amount
              AND lower(destination_address) = lower(withdrawal.destination_address)
              AND status = 'failed'
              AND destination_tag IS NOT DISTINCT FROM withdrawal.destination_tag
           OFFSET 0) AS earlier
     CROSS JOIN LATERAL (
           SELECT blockchain_id, tx_hash, FALSE AS by_hand
             FROM public.signed_transaction_intents WHERE withdrawal_id = earlier.id
           UNION ALL
           -- A payment by hand with its Bitcoin coin ends the wait and pays: an uncounted treasury raises no incident.
           -- It may pay several payouts, and is named only while a transfer is left for one more.
           SELECT withdrawal.blockchain_id, spender.tx_hash, TRUE
             FROM public.bitcoin_payout_coin_spender(earlier.id, withdrawal.blockchain_id, TRUE) AS spender (tx_hash)
            WHERE spender.tx_hash IS NOT NULL
           OFFSET 0) AS own
      -- The first at or after its unique key, as in ended_payout_may_land.
      LEFT JOIN LATERAL (
           SELECT id, blockchain_id, tx_hash, state FROM public.chain_transactions AS nearest
            WHERE (nearest.blockchain_id, nearest.tx_hash) >= (own.blockchain_id, own.tx_hash)
            ORDER BY nearest.blockchain_id, nearest.tx_hash
            LIMIT 1) AS landed
        ON landed.blockchain_id = own.blockchain_id AND landed.tx_hash = own.tx_hash AND landed.state <> 'reverted'
      LEFT JOIN public.treasury_incidents AS incident
        ON incident.chain_transaction_id = landed.id AND incident.chain_asset_id = withdrawal.chain_asset_id
       AND incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
       AND landed.state = 'confirmed'
     WHERE withdrawal.id = p_withdrawal_id AND withdrawal.kind = 'payout' AND earlier.kind = 'payout'
       AND incident.paid_no_payout IS NOT TRUE
       AND CASE WHEN landed.id IS NULL THEN public.ended_payout_may_land(earlier.id)
                ELSE landed.state <> 'confirmed' OR own.by_hand
                     OR public.withdrawal_transaction_outcome(earlier.id, landed.id) IS NOT FALSE
                        -- One transfer ends one payout.
                        AND NOT EXISTS (SELECT 1 FROM (SELECT kind, status FROM public.withdrawals
                                                        WHERE chain_transaction_id = landed.id OFFSET 0) AS ended
                                         WHERE ended.kind = 'payout' AND ended.status = 'confirmed') END
       AND NOT EXISTS (
           SELECT 1 FROM public.repeated_payout_releases AS released
            WHERE released.withdrawal_id = withdrawal.id AND released.chain_transaction_id = landed.id)
     ORDER BY 3, 1
$$;

REVOKE ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) TO fiatless_admin;
