-- The console's Held payments, newest first in each status, its badge and the age of the oldest open one.
CREATE INDEX idx_payment_holds_listing ON public.payment_holds (status, created_at, id);
