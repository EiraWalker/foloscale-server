// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package database

import "database/sql"

func migrateFoloInstances(tx *sql.Tx) error {
	var applied bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM folo_schema_migrations WHERE version=3)").Scan(&applied); err != nil {
		return err
	}
	if applied {
		return nil
	}
	_, err := tx.Exec(`
 ALTER TABLE folo_subscriptions DROP CONSTRAINT folo_subscriptions_user_id_logical_url_key;
 CREATE UNIQUE INDEX folo_subscriptions_logical_binding
 ON folo_subscriptions (user_id, logical_url, COALESCE(instance_id, 0))
 WHERE logical_url IS NOT NULL;
 INSERT INTO folo_schema_migrations VALUES (3);
 `)
	return err
}

func migrateFoloHubPreferences(tx *sql.Tx) error {
	var applied bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM folo_schema_migrations WHERE version=4)").Scan(&applied); err != nil || applied {
		return err
	}
	_, err := tx.Exec(`
 ALTER TABLE folo_rsshub_selection ALTER COLUMN instance_id DROP NOT NULL,
   ADD COLUMN fallback_order bigint[] NOT NULL DEFAULT '{}';
 -- A historical NULL binding was the server-managed instance, not inheritance.
 ALTER TABLE folo_subscriptions ADD COLUMN inherit_primary boolean NOT NULL DEFAULT false,
   ADD COLUMN legacy_duplicate boolean NOT NULL DEFAULT false;
 WITH ranked AS (
   SELECT feed_id, row_number() OVER (PARTITION BY user_id,logical_url ORDER BY feed_id) AS occurrence
   FROM folo_subscriptions WHERE logical_url IS NOT NULL
 )
 UPDATE folo_subscriptions AS sub SET legacy_duplicate=true
 FROM ranked WHERE occurrence>1 AND sub.feed_id=ranked.feed_id;
 DROP INDEX folo_subscriptions_logical_binding;
 CREATE UNIQUE INDEX folo_subscriptions_logical_identity ON folo_subscriptions(user_id,logical_url)
 WHERE logical_url IS NOT NULL AND NOT legacy_duplicate;
 INSERT INTO folo_schema_migrations VALUES (4);
 `)
	return err
}
