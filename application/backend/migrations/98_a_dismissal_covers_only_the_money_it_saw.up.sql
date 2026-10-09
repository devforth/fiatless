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

-- What each dismissal covered, by effect: it offsets an arrival only while unrequested_arrivals lists it.
CREATE TABLE public.unrequested_arrival_dismissals (
    chain_effect_id uuid NOT NULL,
    incident_id uuid NOT NULL,
    CONSTRAINT unrequested_arrival_dismissals_pkey PRIMARY KEY (chain_effect_id),
    CONSTRAINT fk_unrequested_arrival_dismissals_effect
        FOREIGN KEY (chain_effect_id) REFERENCES public.chain_effects (id),
    CONSTRAINT fk_unrequested_arrival_dismissals_incident
        FOREIGN KEY (incident_id) REFERENCES public.unrequested_arrival_incidents (id)
);

ALTER TABLE public.unrequested_arrival_dismissals OWNER TO fiatless_schema_owner;

CREATE INDEX idx_unrequested_arrival_dismissals_incident ON public.unrequested_arrival_dismissals (incident_id);

-- Evidence: the door inserts, nothing edits or erases.
GRANT SELECT, INSERT ON TABLE public.unrequested_arrival_dismissals TO fiatless_runtime;

-- Earlier dismissals cover the listed arrivals confirmed before they closed, oldest first, up to what they recorded.
WITH legacy AS (
    SELECT dismissal.id, dismissal.deposit_wallet_id, dismissal.chain_asset_id, dismissal.closed_at,
           sum(dismissal.amount) OVER (
               PARTITION BY dismissal.deposit_wallet_id, dismissal.chain_asset_id
               ORDER BY dismissal.closed_at, dismissal.id) AS covered_through
      FROM public.unrequested_arrival_incidents AS dismissal
     WHERE dismissal.status = 'dismissed'
       AND NOT EXISTS (
           SELECT 1 FROM public.unrequested_arrival_incidents AS accepted
            WHERE accepted.deposit_wallet_id = dismissal.deposit_wallet_id
              AND accepted.chain_asset_id = dismissal.chain_asset_id
              AND accepted.status = 'accepted' AND accepted.closed_at > dismissal.closed_at)
), listed AS (
    SELECT arrival.chain_effect_id, arrival.deposit_wallet_id, arrival.chain_asset_id, payment.confirmed_at,
           sum(arrival.amount) OVER (
               PARTITION BY arrival.deposit_wallet_id, arrival.chain_asset_id
               ORDER BY payment.confirmed_at, arrival.block_position, arrival.chain_effect_id) AS running
      FROM public.unrequested_arrivals AS arrival
      JOIN public.chain_transactions AS payment ON payment.id = arrival.chain_transaction_id
)
INSERT INTO public.unrequested_arrival_dismissals (chain_effect_id, incident_id)
SELECT listed.chain_effect_id, covering.id
  FROM listed
 CROSS JOIN LATERAL (
       SELECT legacy.id FROM legacy
        WHERE legacy.deposit_wallet_id = listed.deposit_wallet_id AND legacy.chain_asset_id = listed.chain_asset_id
          AND legacy.covered_through >= listed.running AND legacy.closed_at >= listed.confirmed_at
        ORDER BY legacy.closed_at, legacy.id
        LIMIT 1) AS covering;

COMMIT;
