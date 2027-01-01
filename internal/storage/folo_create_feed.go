// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"database/sql"
	"errors"
	"github.com/lib/pq"
	"miniflux.app/v2/internal/model"
)

var ErrFoloQuota = errors.New("local subscription quota reached")
var ErrFoloCategory = errors.New("no default category")

// CreateFoloFeed commits the feed, entries, logical identity and any import
// result together. No network work runs in this transaction.
func (s *Storage) CreateFoloFeed(ctx context.Context, feed *model.Feed, meta FoloSubscription, category string, quota int, aliases []string, item *FoloImportItem) (int64, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	if item != nil {
		if err = lockFoloJob(ctx, tx, item.User, item.Job); err != nil {
			return 0, false, err
		}
	}
	if err = lockFoloUser(ctx, tx, meta.UserID); err != nil {
		return 0, false, err
	}
	var existing int64
	err = tx.QueryRowContext(ctx, `SELECT f.id FROM feeds f LEFT JOIN folo_subscriptions m ON m.feed_id=f.id
   WHERE f.user_id=$1 AND (f.feed_url=ANY($2) OR m.logical_url=$3) ORDER BY f.id LIMIT 1`,
		meta.UserID, pq.Array(append(aliases, feed.FeedURL)), meta.Logical).Scan(&existing)
	if err == nil {
		if err = finishFoloImport(ctx, tx, item, "existing", "", false, &existing); err != nil {
			return 0, false, err
		}
		return existing, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM feeds WHERE user_id=$1", meta.UserID).Scan(&count); err != nil {
		return 0, false, err
	}
	if count >= quota {
		return 0, false, ErrFoloQuota
	}
	groupID, err := foloCategoryID(ctx, tx, meta.UserID, category)
	if err != nil {
		return 0, false, err
	}
	feed.Category = &model.Category{ID: groupID, UserID: meta.UserID, Title: category}
	if err = insertFeed(tx, feed); err != nil {
		return 0, false, err
	}
	for _, entry := range feed.Entries {
		entry.UserID, entry.FeedID = feed.UserID, feed.ID
		exists, err := s.entryExists(tx, entry)
		if err != nil {
			return 0, false, err
		}
		if !exists {
			if err = s.createEntry(tx, entry); err != nil {
				return 0, false, err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO folo_subscriptions(feed_id,user_id,logical_url,instance_id,inherit_primary,label,view,is_private)
   VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, feed.ID, meta.UserID, meta.Logical, meta.InstanceID, meta.InheritPrimary, meta.Label, meta.View, meta.Private); err != nil {
		return 0, false, err
	}
	if err = finishFoloImport(ctx, tx, item, "succeeded", "", false, &feed.ID); err != nil {
		return 0, false, err
	}
	return feed.ID, true, tx.Commit()
}
