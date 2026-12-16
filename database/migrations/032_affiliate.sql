CREATE TABLE IF NOT EXISTS ts_affiliate_codes (
 user_id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
 code CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 created_at DATETIME NOT NULL,
 KEY ix_affiliate_code_created (created_at,user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS ts_affiliate_relations (
 invitee_user_id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
 inviter_user_id BIGINT UNSIGNED NOT NULL,
 code CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 created_at DATETIME NOT NULL,
 KEY ix_affiliate_inviter_created (inviter_user_id,created_at,invitee_user_id),
 KEY ix_affiliate_relation_code (code)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS ts_affiliate_closure (
 ancestor_user_id BIGINT UNSIGNED NOT NULL,
 descendant_user_id BIGINT UNSIGNED NOT NULL,
 depth INT UNSIGNED NOT NULL,
 PRIMARY KEY (ancestor_user_id,descendant_user_id),
 KEY ix_affiliate_descendant_depth (descendant_user_id,depth,ancestor_user_id),
 KEY ix_affiliate_ancestor_depth (ancestor_user_id,depth,descendant_user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS ts_affiliate_accounts (
 user_id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
 available BIGINT NOT NULL DEFAULT 0,
 withdrawn BIGINT UNSIGNED NOT NULL DEFAULT 0,
 updated_at DATETIME NOT NULL,
 KEY ix_affiliate_account_updated (updated_at,user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS ts_affiliate_events (
 id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
 event_key VARCHAR(100) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 event_type VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 inviter_user_id BIGINT UNSIGNED NOT NULL,
 source_user_id BIGINT UNSIGNED NULL,
 order_id BIGINT UNSIGNED NULL,
 amount BIGINT UNSIGNED NOT NULL,
 status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'pending',
 created_at DATETIME NOT NULL,
 settled_at DATETIME NULL,
 reversed_at DATETIME NULL,
 UNIQUE KEY uq_affiliate_ad_order (event_type,order_id),
 KEY ix_affiliate_settlement (status,id),
 KEY ix_affiliate_summary (inviter_user_id,status,id),
 KEY ix_affiliate_source (source_user_id,event_type,created_at),
 KEY ix_affiliate_order (order_id,status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
