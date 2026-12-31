// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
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
	View           int
	Private        bool
	Created        time.Time
}
type FoloRemap struct {
	FeedID int64
	URL    string
	HubID  *int64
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
func (s *Storage) FoloSelectedHub(ctx context.Context, user int64) (*FoloHub, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT instance_id FROM folo_rsshub_selection WHERE user_id=$1", user).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.FoloHub(ctx, user, id)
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
	_, err := s.db.ExecContext(ctx, "DELETE FROM folo_rsshub_instances WHERE user_id=$1 AND id=$2", user, id)
	return err
}
func (s *Storage) FoloSubscriptions(ctx context.Context, user int64) (map[int64]FoloSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT feed_id,user_id,logical_url,instance_id,label,view,is_private,created_at
 FROM folo_subscriptions WHERE user_id=$1`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]FoloSubscription{}
	for rows.Next() {
		var item FoloSubscription
		if err = rows.Scan(&item.FeedID, &item.UserID, &item.Logical, &item.InstanceID, &item.Label, &item.View, &item.Private, &item.Created); err != nil {
			return nil, err
		}
		out[item.FeedID] = item
	}
	return out, rows.Err()
}
func (s *Storage) PutFoloSubscription(ctx context.Context, item FoloSubscription) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO folo_subscriptions(feed_id,user_id,logical_url,instance_id,label,view,is_private)
 SELECT id,user_id,$3,$4,$5,$6,$7 FROM feeds WHERE user_id=$1 AND id=$2
 ON CONFLICT(feed_id) DO UPDATE SET logical_url=EXCLUDED.logical_url,instance_id=EXCLUDED.instance_id,label=EXCLUDED.label,
  view=EXCLUDED.view,is_private=EXCLUDED.is_private`, item.UserID, item.FeedID, item.Logical, item.InstanceID, item.Label, item.View, item.Private)
	return err
}
func (s *Storage) FoloRSSHubBinding(ctx context.Context, user, feed int64) (string, *FoloHub, error) {
	var logical string
	var hubID *int64
	err := s.db.QueryRowContext(ctx, `SELECT logical_url,instance_id FROM folo_subscriptions
 WHERE user_id=$1 AND feed_id=$2 AND logical_url IS NOT NULL`, user, feed).Scan(&logical, &hubID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil || hubID == nil {
		return logical, nil, err
	}
	h, err := s.FoloHub(ctx, user, *hubID)
	return logical, h, err
}

// Remap the existing native feed rows and their Folo metadata together. Entry and
// feed primary keys stay unchanged. The native scheduler handles subsequent fetches.
func (s *Storage) RemapFoloFeeds(ctx context.Context, user int64, selected *int64, changeSelection bool,
	updated *FoloHub, mappings []FoloRemap) error {
	s.foloRemapMu.Lock()
	defer s.foloRemapMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if updated != nil {
		ciphertext, err := protectHubCredential(user, updated.Base, updated.Key)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE folo_rsshub_instances SET base_url=$1,access_key=$2 WHERE user_id=$3 AND id=$4",
			updated.Base, ciphertext, user, updated.ID); err != nil {
			return err
		}
	}
	if changeSelection {
		if selected == nil {
			_, err = tx.ExecContext(ctx, "DELETE FROM folo_rsshub_selection WHERE user_id=$1", user)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO folo_rsshub_selection(user_id,instance_id) VALUES($1,$2)
   ON CONFLICT(user_id) DO UPDATE SET instance_id=EXCLUDED.instance_id`, user, *selected)
		}
		if err != nil {
			return err
		}
	}
	for _, mapping := range mappings {
		outcome, err := tx.ExecContext(ctx, `UPDATE feeds SET feed_url=$1, etag_header='',last_modified_header='',
    parsing_error_count=0,parsing_error_msg='',next_check_at=NOW()
    WHERE user_id=$2 AND id=$3`, mapping.URL, user, mapping.FeedID)
		if err != nil {
			return err
		}
		if rows, err := outcome.RowsAffected(); err != nil || rows != 1 {
			return errors.New("feed changed during RSSHub remap")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE folo_subscriptions SET instance_id=$1 WHERE user_id=$2 AND feed_id=$3",
			mapping.HubID, user, mapping.FeedID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
