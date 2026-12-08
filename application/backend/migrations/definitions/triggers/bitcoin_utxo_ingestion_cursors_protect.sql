-- Rule: a Bitcoin UTXO ingestion cursor keeps its identity and never moves back.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_bitcoin_utxo_cursor.
-- Without it: coin ingestion could re-read and double count coins.
CREATE TRIGGER bitcoin_utxo_ingestion_cursors_protect BEFORE UPDATE ON public.bitcoin_utxo_ingestion_cursors FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_cursor();
COMMENT ON TRIGGER bitcoin_utxo_ingestion_cursors_protect ON public.bitcoin_utxo_ingestion_cursors IS
    'Rule: a Bitcoin UTXO ingestion cursor keeps its identity and never moves back. Mechanism: re-check only: '
    'BEFORE UPDATE row trigger running protect_bitcoin_utxo_cursor. Without it: coin ingestion could re-read and '
    'double count coins.';
