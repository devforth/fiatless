BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 210 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The connections of the operators' own AI clients (@adminforth/mcp's auth secrets): a secret an operator made, or an
-- OAuth sign-in. Only the console reads and writes them; each acts as its account, and goes with it.
CREATE TABLE public.mcp_connections (
    id uuid NOT NULL,
    name text NOT NULL,
    secret_hash text NOT NULL,
    user_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    last_used_by_agent text,
    read_only boolean NOT NULL DEFAULT true,
    oauth_client_id text,
    CONSTRAINT mcp_connections_pkey PRIMARY KEY (id),
    CONSTRAINT mcp_connections_secret_hash_key UNIQUE (secret_hash),
    CONSTRAINT ck_mcp_connections_name_not_blank CHECK (btrim(name) <> ''),
    CONSTRAINT ck_mcp_connections_name_length CHECK (char_length(name) <= 255),
    CONSTRAINT ck_mcp_connections_secret_hash CHECK (secret_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_mcp_connections_last_used_by_agent_length CHECK (char_length(last_used_by_agent) <= 255),
    CONSTRAINT ck_mcp_connections_oauth_client_id_length CHECK (char_length(oauth_client_id) <= 2048),
    CONSTRAINT fk_mcp_connections_user FOREIGN KEY (user_id)
        REFERENCES public.admin_users (id) ON DELETE CASCADE
);
COMMENT ON TABLE public.mcp_connections IS
    'The MCP connections of the operators'' own AI clients: an auth secret or an OAuth sign-in, each acting as its '
    'account. Read-only unless read_only is false and the account holds custom:mcp.full.';
COMMENT ON COLUMN public.mcp_connections.secret_hash IS
    'sha256 of the auth secret, or of the OAuth grant''s current refresh token; the secret itself is never stored.';

CREATE INDEX idx_mcp_connections_user ON public.mcp_connections (user_id, created_at DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.mcp_connections TO fiatless_admin;

COMMIT;
