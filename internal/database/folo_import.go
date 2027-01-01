// SPDX-License-Identifier: Apache-2.0
package database

import "database/sql"

func migrateFoloImport(tx *sql.Tx) error {
	var applied bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM folo_schema_migrations WHERE version=5)").Scan(&applied); err != nil || applied {
		return err
	}
	_, err := tx.Exec(`
	CREATE TABLE folo_import_jobs (
		id text PRIMARY KEY,
		user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		request_key text NOT NULL,
		created_at timestamptz NOT NULL DEFAULT NOW(),
		finished_at timestamptz,
		canceled boolean NOT NULL DEFAULT false,
		UNIQUE(user_id,request_key)
	);
	CREATE TABLE folo_import_items (
		job_id text NOT NULL REFERENCES folo_import_jobs(id) ON DELETE CASCADE,
		position integer NOT NULL,
		url text NOT NULL,
		host text NOT NULL,
		title text,
		category text,
		view integer NOT NULL,
		is_private boolean,
		hidden boolean,
		status text NOT NULL DEFAULT 'pending'
			CHECK(status IN ('pending','fetching','retrying','existing','succeeded','failed','canceled')),
		attempt integer NOT NULL DEFAULT 0,
		lease_until timestamptz,
		reason text NOT NULL DEFAULT '',
		retryable boolean NOT NULL DEFAULT false,
		feed_id bigint REFERENCES feeds(id) ON DELETE SET NULL,
		PRIMARY KEY(job_id,position)
	);
	CREATE INDEX folo_import_work ON folo_import_items(status,lease_until,host);
	INSERT INTO folo_schema_migrations VALUES (5);
	`)
	return err
}
