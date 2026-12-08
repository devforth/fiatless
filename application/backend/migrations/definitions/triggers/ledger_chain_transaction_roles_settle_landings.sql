-- Rule: a new sweep role on a transaction settles its landing.
-- Mechanism: kept total: AFTER INSERT statement trigger running settle_landings_of_roles.
-- Without it: a sweep's landing would keep waiting after its transaction got its role.
CREATE TRIGGER ledger_chain_transaction_roles_settle_landings AFTER INSERT ON public.ledger_chain_transaction_roles REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_roles();
COMMENT ON TRIGGER ledger_chain_transaction_roles_settle_landings ON public.ledger_chain_transaction_roles IS
    'Rule: a new sweep role on a transaction settles its landing. Mechanism: kept total: AFTER INSERT statement '
    'trigger running settle_landings_of_roles. Without it: a sweep''s landing would keep waiting after its '
    'transaction got its role.';
