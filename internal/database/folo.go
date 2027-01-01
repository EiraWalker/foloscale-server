// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package database

import "database/sql"

func migrateFolo(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(71980054);
 CREATE TABLE IF NOT EXISTS folo_schema_migrations (version integer PRIMARY KEY)`); err != nil {
		return err
	}
	var applied bool
	if err = tx.QueryRow("SELECT EXISTS (SELECT 1 FROM folo_schema_migrations WHERE version=1)").Scan(&applied); err != nil {
		return err
	}
	if !applied {
		if _, err = tx.Exec(`
  CREATE TABLE folo_sessions (
   id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
   user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
   token_hash bytea NOT NULL UNIQUE,
   created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
   expires_at timestamptz NOT NULL
  );
  CREATE INDEX folo_sessions_expires ON folo_sessions(expires_at);
  CREATE TABLE folo_rsshub_instances (
   id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
   user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
   base_url text NOT NULL,
   access_key text NOT NULL DEFAULT '',
   created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
   UNIQUE (user_id,base_url),
   UNIQUE (user_id,id)
  );
  CREATE TABLE folo_rsshub_selection (
   user_id bigint PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
   instance_id bigint NOT NULL,
   FOREIGN KEY (user_id,instance_id) REFERENCES folo_rsshub_instances(user_id,id) ON DELETE CASCADE
  );
  CREATE TABLE folo_subscriptions (
   feed_id bigint PRIMARY KEY REFERENCES feeds(id) ON DELETE CASCADE,
   user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
   logical_url text,
   instance_id bigint,
   label text,
   view integer NOT NULL DEFAULT 0,
   is_private boolean NOT NULL DEFAULT true,
   created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
   FOREIGN KEY (user_id,instance_id) REFERENCES folo_rsshub_instances(user_id,id),
   UNIQUE (user_id,logical_url)
  );
  CREATE INDEX folo_subscriptions_user ON folo_subscriptions(user_id);
  INSERT INTO folo_schema_migrations VALUES (1);
  `); err != nil {
			return err
		}
	}
	if err = tx.QueryRow("SELECT EXISTS (SELECT 1 FROM folo_schema_migrations WHERE version=2)").Scan(&applied); err != nil {
		return err
	}
	if !applied {
		if err = migrateFoloSync(tx); err != nil {
			return err
		}
	}
	if err := migrateFoloInstances(tx); err != nil {
		return err
	}
	if err := migrateFoloHubPreferences(tx); err != nil {
		return err
	}
	if err := migrateFoloImport(tx); err != nil {
		return err
	}
	return tx.Commit()
}
