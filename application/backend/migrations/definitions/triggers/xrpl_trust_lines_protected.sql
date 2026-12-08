-- Rule: an XRPL trust line observation is never deleted, keeps its identity, never moves back to an older ledger,
--   and exists only for an issued asset of its own network.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running protect_xrpl_trust_line.
-- Without it: a closed line could read as never provisioned, or a native XRP row govern issued-currency checks.
CREATE TRIGGER xrpl_trust_lines_protected BEFORE INSERT OR DELETE OR UPDATE ON public.xrpl_trust_lines FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_trust_line();
COMMENT ON TRIGGER xrpl_trust_lines_protected ON public.xrpl_trust_lines IS
    'Rule: an XRPL trust line observation is never deleted, keeps its identity, never moves back to an older '
    'ledger, and exists only for an issued asset of its own network. Mechanism: re-check only: BEFORE INSERT or '
    'DELETE or UPDATE row trigger running protect_xrpl_trust_line. Without it: a closed line could read as never '
    'provisioned, or a native XRP row govern issued-currency checks.';
