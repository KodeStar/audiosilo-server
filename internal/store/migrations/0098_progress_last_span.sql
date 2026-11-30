-- fe#421 (Sync v2): the listen span that last placed a progress row, as its
-- device sent it (catalog.ListeningLastSpan), recorded at the version that
-- write left and read only while the row is still at it. NULL = unknown.
ALTER TABLE progress ADD COLUMN last_span_end TEXT;
ALTER TABLE progress ADD COLUMN last_span_pos REAL;
ALTER TABLE progress ADD COLUMN last_span_version INTEGER;
