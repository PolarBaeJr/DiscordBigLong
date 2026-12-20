CREATE TABLE channel_summaries (
  channel_id TEXT NOT NULL,
  epoch INTEGER NOT NULL,
  summary TEXT NOT NULL CHECK (char_length(summary) <= 2000),
  through_id TEXT NOT NULL,
  message_count INTEGER NOT NULL DEFAULT 0 CHECK (message_count >= 0),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (channel_id, epoch)
);
