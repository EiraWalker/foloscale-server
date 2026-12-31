// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lib/pq"
)

const FoloUncategorized = "All"

var ErrFoloFeedNotFound = errors.New("feed not found")
var ErrFoloCategoryNotFound = errors.New("category not found")
var ErrFoloRSSHubFeedRequired = errors.New("RSSHub subscription required")

type FoloFeedProperties struct {
	Category, Title       *string
	View                  *int
	Hidden, Private       *bool
	HubOverride           *int64 // -1 inherits, 0 selects the server-managed instance
	RemoveEmptyCategories bool
}

func foloCategoryID(ctx context.Context, tx *sql.Tx, user int64, title string) (int64, error) {
	if title == "" {
		title = FoloUncategorized
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM categories WHERE user_id=$1 AND lower(title)=lower($2)
 ORDER BY title=$2 DESC,id LIMIT 1`, user, title).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `INSERT INTO categories (user_id,title) VALUES ($1,$2) RETURNING id`, user, title).Scan(&id)
	}
	return id, err
}

func lockFoloUser(ctx context.Context, tx *sql.Tx, user int64) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('folo-management:' || $1::text,0))`, user)
	return err
}

func (s *Storage) UpdateFoloFeeds(ctx context.Context, user int64, ids []int64, props FoloFeedProperties) error {
	s.foloRemapMu.Lock()
	defer s.foloRemapMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockFoloUser(ctx, tx, user); err != nil {
		return err
	}
	var formerCategories []int64
	if props.RemoveEmptyCategories {
		formerCategories, err = foloFeedCategoryIDs(ctx, tx, user, ids)
		if err != nil {
			return err
		}
	}
	var category *int64
	if props.Category != nil {
		id, err := foloCategoryID(ctx, tx, user, *props.Category)
		if err != nil {
			return err
		}
		category = &id
	}
	result, err := tx.ExecContext(ctx, `UPDATE feeds SET category_id=COALESCE($3,category_id),
 hide_globally=COALESCE($4,hide_globally) WHERE user_id=$1 AND id=ANY($2)`, user, pq.Array(ids), category, props.Hidden)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != int64(len(ids)) {
		return ErrFoloFeedNotFound
	}
	if props.HubOverride != nil {
		result, err := tx.ExecContext(ctx, `UPDATE folo_subscriptions SET
 instance_id=CASE WHEN $3>0 THEN $3 ELSE NULL END, inherit_primary=($3<0)
 WHERE user_id=$1 AND feed_id=ANY($2) AND logical_url IS NOT NULL`, user, pq.Array(ids), *props.HubOverride)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != int64(len(ids)) {
			if err != nil {
				return err
			}
			return ErrFoloRSSHubFeedRequired
		}
	}
	if props.Title != nil || props.View != nil || props.Private != nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO folo_subscriptions(feed_id,user_id,label,view,is_private)
 SELECT id,user_id,$3,COALESCE($4,0),COALESCE($5,true) FROM feeds WHERE user_id=$1 AND id=ANY($2)
 ON CONFLICT(feed_id) DO UPDATE SET label=COALESCE($3,folo_subscriptions.label),
 view=COALESCE($4,folo_subscriptions.view),is_private=COALESCE($5,folo_subscriptions.is_private)`,
			user, pq.Array(ids), props.Title, props.View, props.Private)
		if err != nil {
			return err
		}
	}
	if len(formerCategories) != 0 {
		if err := deleteEmptyFoloCategories(ctx, tx, user, formerCategories); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Storage) RenameFoloCategory(ctx context.Context, user int64, from, to string, view int) error {
	s.foloRemapMu.Lock()
	defer s.foloRemapMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockFoloUser(ctx, tx, user); err != nil {
		return err
	}
	var category int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM categories WHERE user_id=$1 AND title=$2`, user, from).Scan(&category)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrFoloCategoryNotFound
	}
	if err != nil {
		return err
	}
	if from == to {
		return tx.Commit()
	}
	var target int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM categories WHERE user_id=$1 AND lower(title)=lower($2) AND id<>$3
 ORDER BY title=$2 DESC,id LIMIT 1`, user, to, category).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) && view < 0 {
		_, err = tx.ExecContext(ctx, `UPDATE categories SET title=$3 WHERE user_id=$1 AND id=$2`, user, category, to)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `INSERT INTO categories (user_id,title) VALUES ($1,$2) RETURNING id`, user, to).Scan(&target)
	}
	if err != nil {
		return err
	}
	if target == category {
		return tx.Commit()
	}
	result, err := tx.ExecContext(ctx, `UPDATE feeds f SET category_id=$3 WHERE f.user_id=$1 AND f.category_id=$2
 AND ($4::integer<0 OR COALESCE((SELECT view FROM folo_subscriptions WHERE feed_id=f.id),0)=$4)`, user, category, target, view)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 && view >= 0 {
		if err != nil {
			return err
		}
		return ErrFoloCategoryNotFound
	}
	if err := deleteEmptyFoloCategories(ctx, tx, user, []int64{category}); err != nil {
		return err
	}
	return tx.Commit()
}

func foloFeedCategoryIDs(ctx context.Context, tx *sql.Tx, user int64, ids []int64) ([]int64, error) {
	var categories []int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(array_agg(DISTINCT category_id),ARRAY[]::bigint[])
 FROM feeds WHERE user_id=$1 AND id=ANY($2)`, user, pq.Array(ids)).Scan(pq.Array(&categories))
	return categories, err
}

func deleteEmptyFoloCategories(ctx context.Context, tx *sql.Tx, user int64, categoryIDs []int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM categories c WHERE c.user_id=$1 AND c.id=ANY($2) AND c.title<>$3
 AND NOT EXISTS (SELECT 1 FROM feeds WHERE category_id=c.id)`, user, pq.Array(categoryIDs), FoloUncategorized)
	return err
}

func (s *Storage) DeleteFoloFeeds(ctx context.Context, user int64, ids []int64, removeEmptyCategories bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockFoloUser(ctx, tx, user); err != nil {
		return err
	}
	var categoryIDs []int64
	if removeEmptyCategories {
		categoryIDs, err = foloFeedCategoryIDs(ctx, tx, user, ids)
		if err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM feeds WHERE user_id=$1 AND id=ANY($2)`, user, pq.Array(ids)); err != nil {
		return err
	}
	if len(categoryIDs) > 0 {
		if err := deleteEmptyFoloCategories(ctx, tx, user, categoryIDs); err != nil {
			return err
		}
	}
	return tx.Commit()
}
