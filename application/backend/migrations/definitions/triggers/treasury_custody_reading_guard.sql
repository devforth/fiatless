-- Rule: a treasury custody reading keeps its network and asset and moves forward only.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_treasury_custody_reading.
-- Without it: an older chain reading could overwrite a newer one in the custody check.
CREATE TRIGGER treasury_custody_reading_guard BEFORE UPDATE ON public.treasury_custody FOR EACH ROW EXECUTE FUNCTION public.protect_treasury_custody_reading();
COMMENT ON TRIGGER treasury_custody_reading_guard ON public.treasury_custody IS
    'Rule: a treasury custody reading keeps its network and asset and moves forward only. Mechanism: re-check only:'
    ' BEFORE UPDATE row trigger running protect_treasury_custody_reading. Without it: an older chain reading could '
    'overwrite a newer one in the custody check.';
