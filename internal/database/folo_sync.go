// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package database

import "database/sql"

func migrateFoloSync(tx *sql.Tx) error {
	// Native mutations write the outbox in their own transaction. Publication assigns
	// cursors only after those transactions are visible, so a slow transaction cannot
	// commit an event behind a cursor already returned to a device.
	_, err := tx.Exec(`
	CREATE SEQUENCE folo_sync_ids MAXVALUE 9007199254740991;
	CREATE TABLE folo_sync_heads (
		user_id bigint PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
		head bigint NOT NULL,
		floor bigint NOT NULL DEFAULT 0
	);
	CREATE TABLE folo_sync_log (
		queue_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		sync_id bigint UNIQUE,
		model text NOT NULL,
		model_id text,
		action text NOT NULL,
		payload jsonb,
		created_at timestamptz NOT NULL DEFAULT clock_timestamp()
	);
	CREATE INDEX folo_sync_pending ON folo_sync_log(user_id,queue_id) WHERE sync_id IS NULL;
	CREATE INDEX folo_sync_published ON folo_sync_log(user_id,sync_id) WHERE sync_id IS NOT NULL;
	CREATE TABLE folo_settings (
		user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		tab text NOT NULL CHECK (tab IN ('appearance','general')),
		payload jsonb NOT NULL,
		updated_at timestamptz NOT NULL,
		version bigint NOT NULL DEFAULT 1,
		PRIMARY KEY (user_id,tab)
	);

	CREATE FUNCTION folo_sync_feed() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		IF TG_OP = 'DELETE' THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			SELECT id,'subscription',OLD.id::text,'D' FROM users WHERE id=OLD.user_id;
		ELSIF TG_OP = 'INSERT' THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			VALUES (NEW.user_id,'subscription',NEW.id::text,'I');
		ELSIF ROW(NEW.title,NEW.feed_url,NEW.site_url,NEW.description,NEW.parsing_error_count,NEW.parsing_error_msg)
			IS DISTINCT FROM ROW(OLD.title,OLD.feed_url,OLD.site_url,OLD.description,OLD.parsing_error_count,OLD.parsing_error_msg) THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			VALUES (NEW.user_id,'subscription',NEW.id::text,'I');
		ELSIF ROW(NEW.category_id,NEW.hide_globally) IS DISTINCT FROM ROW(OLD.category_id,OLD.hide_globally) THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			VALUES (NEW.user_id,'subscription',NEW.id::text,'U');
		END IF;
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_feeds AFTER INSERT OR UPDATE OR DELETE ON feeds
		FOR EACH ROW EXECUTE FUNCTION folo_sync_feed();

	CREATE FUNCTION folo_sync_feed_icon() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		INSERT INTO folo_sync_log(user_id,model,model_id,action)
		SELECT f.user_id,'subscription',f.id::text,'I' FROM feeds f JOIN users u ON u.id=f.user_id
		WHERE f.id=COALESCE(NEW.feed_id,OLD.feed_id);
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_feed_icons AFTER INSERT OR UPDATE OR DELETE ON feed_icons
		FOR EACH ROW EXECUTE FUNCTION folo_sync_feed_icon();

	CREATE FUNCTION folo_sync_subscription() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		IF TG_OP = 'DELETE' THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			SELECT f.user_id,'subscription',f.id::text,'I' FROM feeds f JOIN users u ON u.id=f.user_id WHERE f.id=OLD.feed_id;
		ELSIF TG_OP = 'INSERT' THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			VALUES (NEW.user_id,'subscription',NEW.feed_id::text,
				CASE WHEN NEW.logical_url IS NOT NULL THEN 'I' ELSE 'U' END);
		ELSIF ROW(NEW.logical_url,NEW.instance_id) IS DISTINCT FROM ROW(OLD.logical_url,OLD.instance_id) THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			VALUES (NEW.user_id,'subscription',NEW.feed_id::text,'I');
		ELSIF ROW(NEW.label,NEW.view,NEW.is_private) IS DISTINCT FROM ROW(OLD.label,OLD.view,OLD.is_private) THEN
			INSERT INTO folo_sync_log(user_id,model,model_id,action)
			VALUES (NEW.user_id,'subscription',NEW.feed_id::text,'U');
		END IF;
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_subscriptions AFTER INSERT OR UPDATE OR DELETE ON folo_subscriptions
		FOR EACH ROW EXECUTE FUNCTION folo_sync_subscription();

	CREATE FUNCTION folo_sync_category() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		INSERT INTO folo_sync_log(user_id,model,model_id,action)
		SELECT user_id,'subscription',id::text,'U' FROM feeds WHERE category_id=NEW.id ORDER BY id;
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_categories AFTER UPDATE OF title,hide_globally ON categories
		FOR EACH ROW WHEN (ROW(NEW.title,NEW.hide_globally) IS DISTINCT FROM ROW(OLD.title,OLD.hide_globally))
		EXECUTE FUNCTION folo_sync_category();

	CREATE FUNCTION folo_sync_entry_insert() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		INSERT INTO folo_sync_log(user_id,model,model_id,action,payload)
		SELECT user_id,'timeline',feed_id::text,'N',jsonb_build_object(
			'count',count(*),'unread',count(*) FILTER (WHERE status='unread'),
			'latestPublishedAt',max(published_at))
		FROM new_entries WHERE status <> 'removed' GROUP BY user_id,feed_id ORDER BY user_id,feed_id;

		INSERT INTO folo_sync_log(user_id,model,model_id,action,payload)
		SELECT e.user_id,'collection',e.id::text,'I',jsonb_build_object(
			'feedId',e.feed_id,'view',COALESCE(s.view,0),'createdAt',e.changed_at)
		FROM new_entries e LEFT JOIN folo_subscriptions s ON s.feed_id=e.feed_id
		WHERE e.starred AND e.status <> 'removed' ORDER BY e.id;
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_entries_insert AFTER INSERT ON entries
		REFERENCING NEW TABLE AS new_entries FOR EACH STATEMENT EXECUTE FUNCTION folo_sync_entry_insert();

	CREATE FUNCTION folo_sync_entry_update() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		WITH changed AS (
			SELECT n.id,n.user_id,n.feed_id,n.status <> 'unread' AS read,
				(row_number() OVER (PARTITION BY n.user_id,(n.status <> 'unread') ORDER BY n.id)-1)/500 AS batch
			FROM new_entries n JOIN old_entries o USING(id)
			WHERE (n.status='unread') IS DISTINCT FROM (o.status='unread')
		), by_feed AS (
			SELECT user_id,read,batch,feed_id,count(*) AS count
			FROM changed GROUP BY user_id,read,batch,feed_id
		), batch_counts AS (
			SELECT user_id,read,batch,jsonb_object_agg(feed_id,count) AS feeds
			FROM by_feed GROUP BY user_id,read,batch
		), batches AS (
			SELECT user_id,read,batch,jsonb_agg(id ORDER BY id) AS entry_ids
			FROM changed GROUP BY user_id,read,batch
		)
		INSERT INTO folo_sync_log(user_id,model,action,payload)
		SELECT b.user_id,'timeline','U',jsonb_build_object('entryIds',b.entry_ids,'read',b.read,'feeds',c.feeds)
		FROM batches b JOIN batch_counts c USING(user_id,read,batch) ORDER BY b.user_id,b.read,b.batch;

		INSERT INTO folo_sync_log(user_id,model,model_id,action,payload)
		SELECT n.user_id,'collection',n.id::text,
			CASE WHEN n.starred AND n.status <> 'removed' THEN 'I' ELSE 'D' END,
			jsonb_build_object('feedId',n.feed_id,'view',COALESCE(s.view,0),'createdAt',n.changed_at)
		FROM new_entries n JOIN old_entries o USING(id) LEFT JOIN folo_subscriptions s ON s.feed_id=n.feed_id
		WHERE (n.starred AND n.status <> 'removed') IS DISTINCT FROM (o.starred AND o.status <> 'removed')
		ORDER BY n.id;
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_entries_update AFTER UPDATE ON entries
		REFERENCING NEW TABLE AS new_entries OLD TABLE AS old_entries
		FOR EACH STATEMENT EXECUTE FUNCTION folo_sync_entry_update();

	CREATE FUNCTION folo_sync_entry_delete() RETURNS trigger LANGUAGE plpgsql AS $fn$
	BEGIN
		-- A feed deletion already drops its unread count through the subscription action.
		-- A deletion from a live feed still has to remove its unread contribution.
		WITH changed AS (
			SELECT e.id,e.user_id,e.feed_id,
				(row_number() OVER (PARTITION BY e.user_id ORDER BY e.id)-1)/500 AS batch
			FROM old_entries e JOIN feeds f ON f.id=e.feed_id JOIN users u ON u.id=e.user_id
			WHERE e.status='unread'
		), by_feed AS (
			SELECT user_id,batch,feed_id,count(*) AS count
			FROM changed GROUP BY user_id,batch,feed_id
		), batch_counts AS (
			SELECT user_id,batch,jsonb_object_agg(feed_id,count) AS feeds FROM by_feed GROUP BY user_id,batch
		), batches AS (
			SELECT user_id,batch,jsonb_agg(id ORDER BY id) AS entry_ids FROM changed GROUP BY user_id,batch
		)
		INSERT INTO folo_sync_log(user_id,model,action,payload)
		SELECT b.user_id,'timeline','U',jsonb_build_object('entryIds',b.entry_ids,'read',true,'feeds',c.feeds)
		FROM batches b JOIN batch_counts c USING(user_id,batch) ORDER BY b.user_id,b.batch;

		INSERT INTO folo_sync_log(user_id,model,model_id,action,payload)
		SELECT e.user_id,'collection',e.id::text,'D',jsonb_build_object(
			'feedId',e.feed_id,'view',COALESCE(s.view,0),'createdAt',e.changed_at)
		FROM old_entries e JOIN users u ON u.id=e.user_id LEFT JOIN folo_subscriptions s ON s.feed_id=e.feed_id
		WHERE e.starred AND e.status <> 'removed' ORDER BY e.id;
		RETURN NULL;
	END $fn$;
	CREATE TRIGGER folo_sync_entries_delete AFTER DELETE ON entries
		REFERENCING OLD TABLE AS old_entries FOR EACH STATEMENT EXECUTE FUNCTION folo_sync_entry_delete();

	INSERT INTO folo_schema_migrations VALUES (2);
	`)
	return err
}
