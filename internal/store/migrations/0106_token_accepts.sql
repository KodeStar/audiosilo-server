-- tokens.client_accepts (v2.8.0, server#736): the gated content kinds the
-- token's app last listed in X-AudioSilo-Accepts (auth.ParseAccepts: known names
-- only, comma-joined), beside the app it named (0018), so a header-less ?token=
-- request for a stream or a cover goes by them too. Empty until a request lists
-- one. The gate: CONVENTIONS.md, Old-client gates.
ALTER TABLE tokens ADD COLUMN client_accepts TEXT NOT NULL DEFAULT '';
