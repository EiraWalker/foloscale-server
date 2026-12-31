// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

type FoloSyncAction struct {
	ID        int64
	Model     string
	ModelID   *string
	Action    string
	Payload   json.RawMessage
	CreatedAt time.Time
}

type FoloSyncPage struct {
	Actions []FoloSyncAction
	Head    int64
	HasMore bool
	Reset   bool
}

type foloSyncRange struct {
	head, floor int64
}

// withFoloSync publishes the currently visible outbox and pairs it with other
// reads in the same snapshot. A concurrent publisher may change the log while
// this transaction waits for the user lock, in which case PostgreSQL asks us
// to take a new snapshot and try again.
func (s *Storage) withFoloSync(ctx context.Context, user int64, read func(*sql.Tx, foloSyncRange) error) error {
	for {
		err := s.foloSyncTransaction(ctx, user, read)
		var pgErr *pq.Error
		if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (s *Storage) foloSyncTransaction(ctx context.Context, user int64, read func(*sql.Tx, foloSyncRange) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(194347237, $1::integer)`, user); err != nil {
		return err
	}

	// Capture current subscription data only when publishing a pending event. This
	// gives the feed and its metadata a single snapshot, including changes written
	// by native Miniflux. Published payloads are immutable on repeated delta reads.
	// Volatile nextval keeps the assigned CTE materialized on PostgreSQL 12 and
	// later. PostgreSQL 11 materializes CTEs without explicit syntax.
	const publish = `
		WITH pending AS (
			SELECT queue_id,model,model_id,action
			FROM folo_sync_log WHERE user_id=$1 AND sync_id IS NULL ORDER BY queue_id
		), assigned AS (
			SELECT *,nextval('folo_sync_ids') AS id FROM pending ORDER BY queue_id
		), published AS (
			UPDATE folo_sync_log l SET sync_id=a.id,created_at=clock_timestamp(),
				payload=CASE WHEN f.id IS NULL THEN l.payload ELSE jsonb_build_object(
					'feedId',f.id,'userId',f.user_id,'label',s.label,'category',c.title,
					'view',COALESCE(s.view,0),'private',COALESCE(s.is_private,true),
					'hideGlobally',f.hide_globally,'subscribedAt',COALESCE(s.created_at,f.checked_at),
					'logical',s.logical_url,'instanceId',s.instance_id,
					'url',CASE WHEN s.logical_url IS NULL THEN f.feed_url ELSE '' END,
					'title',f.title,'description',f.description,'siteUrl',f.site_url,
					'checkedAt',f.checked_at,'errorCount',f.parsing_error_count,'errorMessage',f.parsing_error_msg,
					'externalIconId',icon.external_id
				) END
			FROM assigned a
			LEFT JOIN feeds f ON a.model='subscription' AND a.action <> 'D'
				AND f.id = (CASE WHEN a.model='subscription' THEN a.model_id END)::bigint AND f.user_id=$1
			LEFT JOIN categories c ON c.id=f.category_id
			LEFT JOIN folo_subscriptions s ON s.feed_id=f.id
			LEFT JOIN LATERAL (
				SELECT i.external_id FROM feed_icons fi JOIN icons i ON i.id=fi.icon_id
				WHERE fi.feed_id=f.id ORDER BY i.id LIMIT 1
			) icon ON true
			WHERE l.queue_id=a.queue_id
			RETURNING l.sync_id
		)
		INSERT INTO folo_sync_heads(user_id,head)
		SELECT $1,max(sync_id) FROM published HAVING count(*)>0
		ON CONFLICT(user_id) DO UPDATE SET head=EXCLUDED.head
	`
	result, err := tx.ExecContext(ctx, publish, user)
	if err != nil {
		return err
	}
	written, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if written > 0 {
		const prune = `
			WITH cutoff AS (
				SELECT GREATEST(
					(SELECT sync_id FROM folo_sync_log WHERE user_id=$1 AND sync_id IS NOT NULL
					 ORDER BY sync_id DESC OFFSET 20000 LIMIT 1),
					(SELECT max(sync_id) FROM folo_sync_log WHERE user_id=$1
					 AND sync_id IS NOT NULL AND created_at < CURRENT_TIMESTAMP - interval '30 days')
				) AS floor
			), removed AS (
				DELETE FROM folo_sync_log l USING cutoff c
				WHERE l.user_id=$1 AND l.sync_id<=c.floor RETURNING l.sync_id
			)
			UPDATE folo_sync_heads SET floor=(SELECT max(sync_id) FROM removed)
			WHERE user_id=$1 AND EXISTS (SELECT 1 FROM removed)
		`
		if _, err := tx.ExecContext(ctx, prune, user); err != nil {
			return err
		}
	}

	var state foloSyncRange
	err = tx.QueryRowContext(ctx, `SELECT head,floor FROM folo_sync_heads WHERE user_id=$1`, user).Scan(&state.head, &state.floor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := read(tx, state); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Storage) FoloSyncHead(ctx context.Context, user int64) (int64, error) {
	var head int64
	err := s.withFoloSync(ctx, user, func(_ *sql.Tx, state foloSyncRange) error {
		head = state.head
		return nil
	})
	return head, err
}

func (s *Storage) FoloSyncDelta(ctx context.Context, user, cursor int64, limit int) (FoloSyncPage, error) {
	var page FoloSyncPage
	err := s.withFoloSync(ctx, user, func(tx *sql.Tx, state foloSyncRange) error {
		page = FoloSyncPage{Actions: []FoloSyncAction{}, Head: state.head}
		if cursor < state.floor || cursor > state.head {
			page.Reset = true
			return nil
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT sync_id,model,model_id,action,payload,created_at FROM folo_sync_log
			WHERE user_id=$1 AND sync_id>$2 ORDER BY sync_id LIMIT $3
		`, user, cursor, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var action FoloSyncAction
			var payload []byte
			if err := rows.Scan(&action.ID, &action.Model, &action.ModelID, &action.Action, &payload, &action.CreatedAt); err != nil {
				return err
			}
			action.Payload = payload
			page.Actions = append(page.Actions, action)
		}
		if len(page.Actions) > limit {
			page.Actions = page.Actions[:limit]
			page.HasMore = true
			page.Head = page.Actions[limit-1].ID
		}
		return rows.Err()
	})
	return page, err
}

func (s *Storage) FoloSyncUnreadSnapshot(ctx context.Context, user int64, view int) (map[int64]int, int64, error) {
	var counts map[int64]int
	var head int64
	err := s.withFoloSync(ctx, user, func(tx *sql.Tx, state foloSyncRange) error {
		head = state.head
		counts = make(map[int64]int)
		rows, err := tx.QueryContext(ctx, `
			SELECT f.id,COALESCE(e.unread,0)
			FROM feeds f
			LEFT JOIN folo_subscriptions s ON s.feed_id=f.id
			LEFT JOIN (
				SELECT feed_id, count(*) AS unread FROM entries
				WHERE user_id=$1 AND status='unread' GROUP BY feed_id
			) e ON e.feed_id=f.id
			WHERE f.user_id=$1 AND ($2<0 OR COALESCE(s.view,0)=$2)
		`, user, view)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var feed int64
			var unread int
			if err := rows.Scan(&feed, &unread); err != nil {
				return err
			}
			counts[feed] = unread
		}
		return rows.Err()
	})
	return counts, head, err
}

func (s *Storage) FoloMarkEntriesRead(ctx context.Context, user int64, ids []int64) (map[int64]int, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH changed AS (
			UPDATE entries SET status='read',changed_at=now()
			WHERE user_id=$1 AND id=ANY($2) AND status='unread' RETURNING feed_id
		)
		SELECT feed_id,count(*) FROM changed GROUP BY feed_id
	`, user, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[int64]int)
	for rows.Next() {
		var feed int64
		var count int
		if err := rows.Scan(&feed, &count); err != nil {
			return nil, err
		}
		counts[feed] = count
	}
	return counts, rows.Err()
}

type FoloSetting struct {
	Tab       string
	Payload   json.RawMessage
	UpdatedAt time.Time
	Version   int64
}

func (s *Storage) FoloSettings(ctx context.Context, user int64) ([]FoloSetting, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tab,payload,updated_at,version FROM folo_settings WHERE user_id=$1 ORDER BY tab
	`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var settings []FoloSetting
	for rows.Next() {
		var row FoloSetting
		if err := rows.Scan(&row.Tab, &row.Payload, &row.UpdatedAt, &row.Version); err != nil {
			return nil, err
		}
		settings = append(settings, row)
	}
	return settings, rows.Err()
}

var ErrFoloSettingsVersion = errors.New("Folo settings version conflict")

func (s *Storage) PutFoloSettings(ctx context.Context, user int64, tab string, patch []byte, expected *int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// The lock also covers a tab that does not have a row to lock yet.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(194347238, $1::integer)`, user); err != nil {
		return 0, err
	}
	var version int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM folo_settings WHERE user_id=$1 AND tab=$2`, user, tab).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if expected != nil && *expected != version {
		return version, ErrFoloSettingsVersion
	}
	if len(patch) == 0 {
		return version, tx.Commit()
	}
	err = tx.QueryRowContext(ctx, `
		WITH changed AS (
			INSERT INTO folo_settings(user_id,tab,payload,updated_at)
			VALUES ($1,$2,$3::jsonb,date_trunc('milliseconds',clock_timestamp()))
			ON CONFLICT (user_id,tab) DO UPDATE SET
				payload=folo_settings.payload || EXCLUDED.payload,
				updated_at=GREATEST(EXCLUDED.updated_at,folo_settings.updated_at+interval '1 millisecond'),
				version=folo_settings.version+1
			WHERE folo_settings.payload IS DISTINCT FROM folo_settings.payload || EXCLUDED.payload
			RETURNING user_id,tab,payload,updated_at,version
		), recorded AS (
			INSERT INTO folo_sync_log(user_id,model,model_id,action,payload)
			SELECT user_id,'setting',tab,'U',jsonb_build_object('payload',payload,'updatedAt',updated_at,'version',version)
			FROM changed
		)
		SELECT version FROM changed
	`, user, tab, patch).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return version, tx.Commit()
}
