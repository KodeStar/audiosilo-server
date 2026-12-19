-- tokens.client_accepts (v2.8.0, server#736): the gated content kinds the
-- token's app last listed in X-AudioSilo-Accepts (auth.ParseAccepts: known names
-- only, comma-joined), beside the app it named (0018), so a header-less ?token=
-- request for a stream or a cover goes by them too. Empty until a request lists
-- one. client_accepts_build is the app/version that request named, '' for none
-- (auth.ClientInfo.build): the list holds for that build alone, also after a
-- server older than this column moved the token's app and left the list. The
-- gate: CONVENTIONS.md, Old-client gates.
ALTER TABLE tokens ADD COLUMN client_accepts TEXT NOT NULL DEFAULT '';
ALTER TABLE tokens ADD COLUMN client_accepts_build TEXT NOT NULL DEFAULT '';
