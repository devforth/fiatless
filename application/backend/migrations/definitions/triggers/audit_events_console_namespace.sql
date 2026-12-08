-- Rule: the console records only admin_user actions in the admin_console namespace, on the database's clock, and
--   the runtime records none there.
-- Mechanism: stamp and re-check: BEFORE INSERT row trigger running validate_console_audit_namespace.
-- Without it: a console entry could pose as a system event, or the runtime's as a person's decision.
CREATE TRIGGER audit_events_console_namespace BEFORE INSERT ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.validate_console_audit_namespace();
COMMENT ON TRIGGER audit_events_console_namespace ON public.audit_events IS
    'Rule: the console records only admin_user actions in the admin_console namespace, on the database''s clock, '
    'and the runtime records none there. Mechanism: stamp and re-check: BEFORE INSERT row trigger running '
    'validate_console_audit_namespace. Without it: a console entry could pose as a system event, or the runtime''s '
    'as a person''s decision.';
