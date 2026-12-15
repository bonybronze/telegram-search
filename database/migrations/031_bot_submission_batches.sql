CREATE TABLE IF NOT EXISTS ts_bot_submission_batch_items (
  bot_id BIGINT UNSIGNED NOT NULL,
  chat_id BIGINT NOT NULL,
  message_id BIGINT NOT NULL,
  line_no SMALLINT UNSIGNED NOT NULL,
  input_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  user_id BIGINT UNSIGNED NOT NULL,
  state VARCHAR(20) NOT NULL DEFAULT 'pending',
  result MEDIUMTEXT NOT NULL,
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL,
  PRIMARY KEY (bot_id,chat_id,message_id,line_no),
  KEY idx_bot_submission_batch_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
