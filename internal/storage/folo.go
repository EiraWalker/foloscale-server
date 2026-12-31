// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/lib/pq"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/rsshub"
)

type FoloSession struct {
	ID, UserID       int64
	Created, Expires time.Time
}
type FoloHub struct {
	ID, UserID int64
	Base, Key  string
	Created    time.Time
}
type FoloSubscription struct {
	FeedID, UserID int64
	Logical, Label *string
	InstanceID     *int64
	InheritPrimary bool
	View           int
	Private        bool
	Created        time.Time
}

func (s *Storage) CreateFoloSession(ctx context.Context, user int64, hash []byte, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM folo_sessions WHERE expires_at<=CURRENT_TIMESTAMP")
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO folo_sessions(user_id,token_hash,expires_at) VALUES($1,$2,$3)", user, hash, expires)
	return err
}
func (s *Storage) FoloSession(ctx context.Context, hash []byte) (*FoloSession, error) {
	var out FoloSession
	err := s.db.QueryRowContext(ctx, "SELECT id,user_id,created_at,expires_at FROM folo_sessions WHERE token_hash=$1 AND expires_at>CURRENT_TIMESTAMP", hash).
		Scan(&out.ID, &out.UserID, &out.Created, &out.Expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &out, err
}
func (s *Storage) ExtendFoloSession(ctx context.Context, id int64, expires time.Time) (time.Time, error) {
	var updated time.Time
	err := s.db.QueryRowContext(ctx, `UPDATE folo_sessions SET expires_at=GREATEST(expires_at,$2)
 WHERE id=$1 AND expires_at>CURRENT_TIMESTAMP RETURNING expires_at`, id, expires).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return updated, err
}
func (s *Storage) DeleteFoloSession(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM folo_sessions WHERE id=$1", id)
	return err
}
func (s *Storage) FoloHubs(ctx context.Context, user int64) ([]FoloHub, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,user_id,base_url,access_key,created_at FROM folo_rsshub_instances WHERE user_id=$1 ORDER BY id", user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FoloHub{}
	for rows.Next() {
		var item FoloHub
		if err = rows.Scan(&item.ID, &item.UserID, &item.Base, &item.Key, &item.Created); err != nil {
			return nil, err
		}
		item.Key, err = restoreHubCredential(item.UserID, item.Base, item.Key)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
func (s *Storage) FoloHub(ctx context.Context, user, id int64) (*FoloHub, error) {
	var item FoloHub
	err := s.db.QueryRowContext(ctx, "SELECT id,user_id,base_url,access_key,created_at FROM folo_rsshub_instances WHERE user_id=$1 AND id=$2", user, id).
		Scan(&item.ID, &item.UserID, &item.Base, &item.Key, &item.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item.Key, err = restoreHubCredential(item.UserID, item.Base, item.Key)
	return &item, err
}

// FoloHubOrder contains the current primary followed by the configured fallbacks.
func (s *Storage) FoloHubOrder(ctx context.Context, user int64) ([]FoloHub, error) {
	var primary *int64
	var order pq.Int64Array
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(instance_id,0),fallback_order FROM folo_rsshub_selection WHERE user_id=$1", user).Scan(&primary, &order)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	hubs, err := s.FoloHubs(ctx, user)
	if err != nil {
		return nil, err
	}
	if base, err := rsshub.Base(os.Getenv("FOLO_RSSHUB_BASE_URL")); err == nil {
		key := os.Getenv("FOLO_RSSHUB_ACCESS_KEY")
		if _, err := rsshub.InstanceScope(base, key); err == nil {
			hubs = append([]FoloHub{{UserID: user, Base: base.String(), Key: key}}, hubs...)
		}
	}
	if len(hubs) == 0 {
		return hubs, nil
	}
	preferred := hubs[0].ID
	if primary != nil && slices.ContainsFunc(hubs, func(h FoloHub) bool { return h.ID == *primary }) {
		preferred = *primary
	}
	available := make(map[int64]FoloHub, len(hubs))
	for _, hub := range hubs {
		available[hub.ID] = hub
	}
	result := make([]FoloHub, 0, len(hubs))
	add := func(id int64) {
		if hub, ok := available[id]; ok {
			result = append(result, hub)
			delete(available, id)
		}
	}
	add(preferred)
	for _, id := range order {
		add(id)
	}
	for _, hub := range hubs {
		add(hub.ID)
	}
	return result, nil
}

func (s *Storage) SetFoloHubOrder(ctx context.Context, user int64, primary int64, order []int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO folo_rsshub_selection(user_id,instance_id,fallback_order)
 VALUES($1,NULLIF($2,0),$3) ON CONFLICT(user_id) DO UPDATE
 SET instance_id=EXCLUDED.instance_id,fallback_order=EXCLUDED.fallback_order`, user, primary, pq.Array(order))
	return err
}

func (s *Storage) UpdateFoloHub(ctx context.Context, user int64, hub FoloHub) error {
	key, err := protectHubCredential(user, hub.Base, hub.Key)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "UPDATE folo_rsshub_instances SET base_url=$1,access_key=$2 WHERE user_id=$3 AND id=$4", hub.Base, key, user, hub.ID)
	return err
}

func (s *Storage) CreateFoloHub(ctx context.Context, user int64, base, key string) error {
	ciphertext, err := protectHubCredential(user, base, key)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO folo_rsshub_instances(user_id,base_url,access_key) VALUES($1,$2,$3)", user, base, ciphertext)
	return err
}
func (s *Storage) DeleteFoloHub(ctx context.Context, user, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM folo_rsshub_instances WHERE user_id=$1 AND id=$2", user, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE folo_rsshub_selection SET fallback_order=array_remove(fallback_order,$2) WHERE user_id=$1", user, id); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Storage) FoloSubscriptions(ctx context.Context, user int64) (map[int64]FoloSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT feed_id,user_id,logical_url,instance_id,inherit_primary,label,view,is_private,created_at
 FROM folo_subscriptions WHERE user_id=$1`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]FoloSubscription{}
	for rows.Next() {
		var item FoloSubscription
		if err = rows.Scan(&item.FeedID, &item.UserID, &item.Logical, &item.InstanceID, &item.InheritPrimary, &item.Label, &item.View, &item.Private, &item.Created); err != nil {
			return nil, err
		}
		out[item.FeedID] = item
	}
	return out, rows.Err()
}
func (s *Storage) PutFoloSubscription(ctx context.Context, item FoloSubscription) error {
	return putFoloSubscription(ctx, s.db, item)
}

// CreateFoloRSSHubFeed makes the logical binding visible as soon as the native
// feed is visible to a scheduling worker.
func (s *Storage) CreateFoloRSSHubFeed(ctx context.Context, feed *model.Feed, item FoloSubscription) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = insertFeed(tx, feed); err != nil {
		return err
	}
	item.FeedID = feed.ID
	if err = putFoloSubscription(ctx, tx, item); err != nil {
		return err
	}
	for _, entry := range feed.Entries {
		entry.FeedID, entry.UserID = feed.ID, feed.UserID
		exists, err := s.entryExists(tx, entry)
		if err != nil {
			return err
		}
		if !exists {
			if err = s.createEntry(tx, entry); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func putFoloSubscription(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, item FoloSubscription) error {

	_, err := db.ExecContext(ctx, `INSERT INTO folo_subscriptions(feed_id,user_id,logical_url,instance_id,inherit_primary,label,view,is_private)
 SELECT id,user_id,$3,$4,$5,$6,$7,$8 FROM feeds WHERE user_id=$1 AND id=$2
 ON CONFLICT(feed_id) DO UPDATE SET logical_url=EXCLUDED.logical_url,instance_id=EXCLUDED.instance_id,
 inherit_primary=EXCLUDED.inherit_primary,label=EXCLUDED.label,view=EXCLUDED.view,is_private=EXCLUDED.is_private`,
		item.UserID, item.FeedID, item.Logical, item.InstanceID, item.InheritPrimary, item.Label, item.View, item.Private)
	return err
}

func (s *Storage) FoloRSSHubBinding(ctx context.Context, user, feed int64) (string, *int64, error) {
	var logical string
	var hubID *int64
	err := s.db.QueryRowContext(ctx, `SELECT logical_url,CASE WHEN inherit_primary THEN NULL ELSE COALESCE(instance_id,0) END
 FROM folo_subscriptions WHERE user_id=$1 AND feed_id=$2 AND logical_url IS NOT NULL`, user, feed).Scan(&logical, &hubID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	return logical, hubID, err
}

// FoloHubAttempts places an explicit override before the account's ordered providers.
func FoloHubAttempts(order []FoloHub, override *int64) []FoloHub {
	if override == nil || len(order) == 0 || order[0].ID == *override {
		return order
	}
	for i, hub := range order {
		if hub.ID == *override {
			result := make([]FoloHub, 0, len(order))
			result = append(result, hub)
			result = append(result, order[:i]...)
			return append(result, order[i+1:]...)
		}
	}
	return order
}
