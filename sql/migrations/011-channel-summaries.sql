CREATE TABLE channel_summaries (
  channel_id text NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  epoch integer NOT NULL,
  summary text NOT NULL CHECK (char_length(summary) <= 2000),
  through_id text NOT NULL,
  message_count integer NOT NULL DEFAULT 0 CHECK (message_count >= 0),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (channel_id, epoch)
);
