-- podcast_feed_state.last_new_episodes (v2.8.0, frontend#466): how many
-- episodes the feed's last successful check added, as the Bridge's
-- podcast.poll result reports it (new_episodes; 0 for a 304). NULL until a
-- check folds on a server that keeps it, and after a success that reports no
-- count (a subscribe, a Bridge before v0.3.0). A failed check keeps it; a
-- show's move copies it (moveShowState). PodcastShow.status.new_episodes reads
-- it, so a player's Check can say what the feed held before the server's
-- re-index of the Bridge's write shows the episodes.
ALTER TABLE podcast_feed_state ADD COLUMN last_new_episodes INTEGER;
