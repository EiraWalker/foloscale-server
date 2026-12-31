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
