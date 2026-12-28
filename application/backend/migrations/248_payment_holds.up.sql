-- A confirmed customer payment that waits at the customer's address for the shop's answer (HOLD_PAYMENTS), one row per
-- credit. The destination's columns are for an answer that names an address.
CREATE TABLE public.payment_holds (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    amount numeric NOT NULL,
    status text NOT NULL DEFAULT 'waiting',
    destination_address text,
    destination_tag bigint,
    usd_value numeric,
    new_destination boolean NOT NULL DEFAULT false,
    approved_by text,
    reason text,
    -- A recovery asked about it while it was on its way: the lost database may have sent it, whatever is answered next.
    restored boolean NOT NULL DEFAULT false,
    answered_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT payment_holds_pkey PRIMARY KEY (id),
    CONSTRAINT uq_payment_holds_credit UNIQUE (chain_transaction_id, deposit_wallet_id, chain_asset_id),
    CONSTRAINT ck_payment_holds_amount CHECK (amount > 0),
    CONSTRAINT ck_payment_holds_status CHECK (status IN ('waiting', 'needs_approval', 'sending', 'released', 'returned')),
    CONSTRAINT ck_payment_holds_destination CHECK (
        (destination_address IS NOT NULL) = (status IN ('needs_approval', 'sending', 'returned'))
    ),
    CONSTRAINT ck_payment_holds_destination_tag CHECK (destination_tag IS NULL OR destination_address IS NOT NULL),
    CONSTRAINT ck_payment_holds_approved_by CHECK (approved_by IS NULL OR status IN ('sending', 'returned')),
    CONSTRAINT ck_payment_holds_answered CHECK (status = 'waiting' OR answered_at IS NOT NULL),
    CONSTRAINT fk_payment_holds_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_payment_holds_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets (id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_payment_holds_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE RESTRICT
);

-- An address's open holds and its last release, each by key however many it has. Not partial: the wallet's foreign key
-- asks it for each address deleted.
CREATE INDEX idx_payment_holds_wallet ON public.payment_holds (deposit_wallet_id, status, answered_at);

GRANT SELECT, INSERT, UPDATE ON public.payment_holds TO fiatless_runtime;
GRANT SELECT ON public.payment_holds TO fiatless_admin;
