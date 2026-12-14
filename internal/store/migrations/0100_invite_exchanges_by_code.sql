-- An invite exchange is remembered per invite code and device, not per pairing
-- token (server#621): a device that lost its answer and redeems the code again
-- (a reload: a new pairing token) replays its own session instead of claiming
-- another use. Deleting the code drops its history; so does its session's row.
-- A device that had two rows (the bug: two pairing tokens) keeps its newest.
CREATE TABLE invite_exchanges_new (
    code_id INTEGER NOT NULL REFERENCES auth_codes(id) ON DELETE CASCADE,
    device_hash TEXT NOT NULL,
    session_id INTEGER NOT NULL UNIQUE REFERENCES tokens(id) ON DELETE CASCADE,
    retry_until TEXT,
    PRIMARY KEY (code_id, device_hash)
);
INSERT OR IGNORE INTO invite_exchanges_new(code_id, device_hash, session_id, retry_until)
    SELECT p.auth_code_id, e.device_hash, e.session_id, e.retry_until
      FROM invite_exchanges e JOIN tokens p ON p.id = e.pairing_id
     WHERE p.auth_code_id IS NOT NULL
     ORDER BY e.session_id DESC;
DROP TABLE invite_exchanges;
ALTER TABLE invite_exchanges_new RENAME TO invite_exchanges;
