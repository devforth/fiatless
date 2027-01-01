-- By key, what spent a Bitcoin coin: the payout checks read every later transaction of the network for it.
CREATE INDEX idx_chain_effects_spent_coin ON public.chain_effects (effect_key) WHERE left(effect_key, 3) = 'in:';
