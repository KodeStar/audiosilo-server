-- An invite exchange is remembered per invite code and device, not per pairing
-- token (server#621): a device that lost its answer and redeems the code again
-- (a reload: a new pairing token) replays its own session instead of claiming
-- another use. Deleting the code drops its history; so does its session's row,
-- and renewing the code (a rotation, which revokes its pairing tokens). A record
-- whose pairing token is revoked is not carried over: a rotation the daily
-- retention hadn't yet swept, or a sign-out everywhere (its session ended too).
-- A device that had two rows (the bug: two pairing tokens) keeps its newest.
--
-- pairing_id stays for a rolled-back server (v2.7.x reads, prunes and writes by
-- it): the pairing token of the row's latest exchange, cleared when the daily
-- retention deletes that token (the record outlives it). Its insert names no
-- code_id, so the trigger below writes the row with its token's code instead,
-- replacing that device's earlier record of the code.
CREATE TABLE invite_exchanges_new (
    code_id INTEGER NOT NULL REFERENCES auth_codes(id) ON DELETE CASCADE,
    device_hash TEXT NOT NULL,
    session_id INTEGER NOT NULL UNIQUE REFERENCES tokens(id) ON DELETE CASCADE,
    retry_until TEXT,
    pairing_id INTEGER REFERENCES tokens(id) ON DELETE SET NULL,
    PRIMARY KEY (code_id, device_hash)
);
INSERT INTO invite_exchanges_new(code_id, device_hash, session_id, retry_until, pairing_id)
    SELECT p.auth_code_id, e.device_hash, e.session_id, e.retry_until, e.pairing_id
      FROM invite_exchanges e JOIN tokens p ON p.id = e.pairing_id
     WHERE p.auth_code_id IS NOT NULL AND p.revoked = 0
       AND e.session_id = (SELECT MAX(e2.session_id)
                             FROM invite_exchanges e2 JOIN tokens p2 ON p2.id = e2.pairing_id
                            WHERE p2.auth_code_id = p.auth_code_id AND p2.revoked = 0
                              AND e2.device_hash = e.device_hash);
DROP TABLE invite_exchanges;
ALTER TABLE invite_exchanges_new RENAME TO invite_exchanges;
CREATE INDEX invite_exchanges_pairing ON invite_exchanges(pairing_id);
CREATE TRIGGER invite_exchanges_by_pairing BEFORE INSERT ON invite_exchanges
WHEN NEW.code_id IS NULL
BEGIN
    INSERT OR REPLACE INTO invite_exchanges(code_id, device_hash, session_id, retry_until, pairing_id)
        SELECT t.auth_code_id, NEW.device_hash, NEW.session_id, NEW.retry_until, NEW.pairing_id
          FROM tokens t WHERE t.id = NEW.pairing_id AND t.auth_code_id IS NOT NULL;
    SELECT RAISE(IGNORE);
END;
