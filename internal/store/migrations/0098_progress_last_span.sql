-- fe#421 (Sync v2): the progress row remembers the listen span that last
-- placed it, as its device sent it, so a watch can tell its own row's place
-- from a later move it made itself. last_span_end is the span's ended_at on
-- that device's own clock (never clock-corrected; fixed-width UTC
-- milliseconds), last_span_pos its to_pos on that device's timeline (before
-- the file remap), both recorded at the version that write left
-- (last_span_version). Read only while the row is still at that version
-- (a finish or unfinish moves it on); every other writer clears them
-- (catalog's endSpanChain: a PUT may keep the version). NULL = unknown.
ALTER TABLE progress ADD COLUMN last_span_end TEXT;
ALTER TABLE progress ADD COLUMN last_span_pos REAL;
ALTER TABLE progress ADD COLUMN last_span_version INTEGER;
