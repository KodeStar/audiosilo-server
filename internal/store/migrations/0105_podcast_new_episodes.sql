-- podcast_feed_state.last_new_episodes (v2.8.0, frontend#466): how many
-- episodes the feed's last successful check added (the podcast.poll result's
-- new_episodes), read as PodcastShow.status.new_episodes. NULL when no check
-- reported one. The rules: CONVENTIONS.md, Podcasts.
ALTER TABLE podcast_feed_state ADD COLUMN last_new_episodes INTEGER;
