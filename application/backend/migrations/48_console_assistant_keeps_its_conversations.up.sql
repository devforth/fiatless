BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 48 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 48: the console assistant's conversations, for fiatless_admin only. Transcripts, not audit:
-- the console deletes them after 30 days; audit_events keeps a row per question and per read.
CREATE TABLE public.agent_sessions (
    id uuid NOT NULL,
    title character varying(255) NOT NULL,
    asker_id uuid NOT NULL,
    -- The plugin moves it on every turn, so it is the last activity.
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    CONSTRAINT agent_sessions_pkey PRIMARY KEY (id)
);

CREATE INDEX idx_agent_sessions_asker ON public.agent_sessions (asker_id, created_at DESC);

-- CASCADE: the plugin deletes a session before its turns.
CREATE TABLE public.agent_turns (
    id uuid NOT NULL,
    session_id uuid NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    prompt text NOT NULL DEFAULT '',
    response text NOT NULL DEFAULT '',
    CONSTRAINT agent_turns_pkey PRIMARY KEY (id),
    CONSTRAINT fk_agent_turns_session FOREIGN KEY (session_id) REFERENCES public.agent_sessions(id) ON DELETE CASCADE
);

CREATE INDEX idx_agent_turns_session ON public.agent_turns (session_id, created_at);

ALTER TABLE public.agent_sessions OWNER TO fiatless_schema_owner;
ALTER TABLE public.agent_turns OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.agent_sessions, public.agent_turns TO fiatless_admin;

DO $proof$
DECLARE
    relation text;
    privilege text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['public.agent_sessions', 'public.agent_turns'] LOOP
        FOREACH privilege IN ARRAY ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE'] LOOP
            IF NOT has_table_privilege('fiatless_admin', relation, privilege) THEN
                RAISE EXCEPTION 'fiatless_admin cannot % %', privilege, relation
                    USING ERRCODE = '42501';
            END IF;
            IF has_table_privilege('fiatless_runtime', relation, privilege) THEN
                RAISE EXCEPTION 'fiatless_runtime can % %', privilege, relation
                    USING ERRCODE = '42501';
            END IF;
        END LOOP;
    END LOOP;
END;
$proof$;

COMMIT;
