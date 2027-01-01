// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

var ErrFoloImportBusy = errors.New("an import is already running")
var ErrFoloImportLost = errors.New("import work no longer held")
var ErrFoloImportEmpty = errors.New("no import items")

type FoloImportItem struct {
	Job, URL, Host       string
	Title, Category      *string
	View                 int
	Private, Hidden      *bool
	User, Index, Attempt int64
	Status, Reason       string
	Retryable            bool
	FeedID               *int64
}
type FoloImportJob struct {
	ID       string
	Created  time.Time
	Finished *time.Time
	Canceled bool
	Items    []FoloImportItem
}

func (s *Storage) StartFoloImport(ctx context.Context, user int64, key string, items []FoloImportItem) (string, error) {
	if len(items) == 0 {
		return "", ErrFoloImportEmpty
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(2043501781, $1::integer)", user); err != nil {
		return "", err
	}
	id := rand.Text()
	if key == "" {
		key = id
	}
	var existing string
	err = tx.QueryRowContext(ctx, "SELECT id FROM folo_import_jobs WHERE user_id=$1 AND request_key=$2", user, key).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var active bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM folo_import_jobs WHERE user_id=$1 AND finished_at IS NULL)", user).Scan(&active)
	if err != nil {
		return "", err
	}
	if active {
		return "", ErrFoloImportBusy
	}
	// Bound the retention of private feed URLs without pruning active tasks.
	if _, err = tx.ExecContext(ctx, "DELETE FROM folo_import_jobs WHERE user_id=$1 AND finished_at<NOW()-INTERVAL '30 days'", user); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO folo_import_jobs(id,user_id,request_key) VALUES($1,$2,$3)", id, user, key); err != nil {
		return "", err
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO folo_import_items(job_id,position,url,host,title,category,view,is_private,hidden) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)")
	if err != nil {
		return "", err
	}
	defer stmt.Close()
	for i, item := range items {
		if _, err = stmt.ExecContext(ctx, id, i, item.URL, item.Host, item.Title, item.Category, item.View, item.Private, item.Hidden); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

func (s *Storage) FoloImport(ctx context.Context, user int64, id string) (*FoloImportJob, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	job := &FoloImportJob{}
	err = tx.QueryRowContext(ctx, `SELECT id,created_at,finished_at,canceled FROM folo_import_jobs
   WHERE user_id=$1 AND ($2='' OR id=$2) ORDER BY created_at DESC,id DESC LIMIT 1`, user, id).
		Scan(&job.ID, &job.Created, &job.Finished, &job.Canceled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT position,url,host,title,category,view,is_private,hidden,status,reason,retryable,feed_id,attempt
   FROM folo_import_items WHERE job_id=$1 ORDER BY position`, job.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		item := FoloImportItem{Job: job.ID, User: user}
		if err = rows.Scan(&item.Index, &item.URL, &item.Host, &item.Title, &item.Category, &item.View, &item.Private, &item.Hidden, &item.Status, &item.Reason, &item.Retryable, &item.FeedID, &item.Attempt); err != nil {
			return nil, err
		}
		job.Items = append(job.Items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return job, tx.Commit()
}

func (s *Storage) ClaimFoloImport(ctx context.Context, workers, perHost int) (*FoloImportItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Serialize leases (not the fetches) across listeners and replicas.
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(2043501782)"); err != nil {
		return nil, err
	}
	item := &FoloImportItem{}
	err = tx.QueryRowContext(ctx, `WITH candidate AS (
  SELECT i.job_id,i.position,j.user_id FROM folo_import_items i JOIN folo_import_jobs j ON j.id=i.job_id
  WHERE j.finished_at IS NULL AND NOT j.canceled
    AND (i.status='pending' OR (i.status IN ('fetching','retrying') AND i.lease_until<=NOW()))
    AND (SELECT count(*) FROM folo_import_items x WHERE x.lease_until>NOW() AND x.status IN ('fetching','retrying'))<$1
    AND (SELECT count(*) FROM folo_import_items x WHERE x.host=i.host AND x.lease_until>NOW() AND x.status IN ('fetching','retrying'))<$2
  ORDER BY j.created_at,i.position FOR UPDATE OF i SKIP LOCKED LIMIT 1
 ) UPDATE folo_import_items i SET status='fetching',attempt=i.attempt+1,lease_until=NOW()+INTERVAL '75 seconds'
  FROM candidate c WHERE i.job_id=c.job_id AND i.position=c.position
  RETURNING i.job_id,c.user_id,i.position,i.url,i.host,i.title,i.category,i.view,i.is_private,i.hidden,i.attempt`, workers, perHost).
		Scan(&item.Job, &item.User, &item.Index, &item.URL, &item.Host, &item.Title, &item.Category, &item.View, &item.Private, &item.Hidden, &item.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return item, tx.Commit()
}

func (s *Storage) FoloImportRetrying(ctx context.Context, i *FoloImportItem) {
	_, _ = s.db.ExecContext(ctx, `UPDATE folo_import_items SET status='retrying'
   WHERE job_id=$1 AND position=$2 AND attempt=$3 AND status='fetching'`, i.Job, i.Index, i.Attempt)
}

func (s *Storage) FoloImportHeld(ctx context.Context, i *FoloImportItem) bool {
	var held bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM folo_import_items
   WHERE job_id=$1 AND position=$2 AND attempt=$3 AND status IN ('fetching','retrying') AND lease_until>NOW())`, i.Job, i.Index, i.Attempt).Scan(&held)
	return err != nil || held // A transient DB failure must not abort the bounded fetch.
}

func lockFoloJob(ctx context.Context, tx *sql.Tx, user int64, job string) error {
	var id string
	return tx.QueryRowContext(ctx, "SELECT id FROM folo_import_jobs WHERE id=$1 AND user_id=$2 FOR UPDATE", job, user).Scan(&id)
}

func finishFoloImport(ctx context.Context, tx *sql.Tx, i *FoloImportItem, status, reason string, retryable bool, feedID *int64) error {
	if i == nil {
		return nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE folo_import_items SET status=$4,reason=$5,retryable=$6,feed_id=$7,lease_until=NULL
   WHERE job_id=$1 AND position=$2 AND attempt=$3 AND status IN ('fetching','retrying') AND lease_until>NOW()`,
		i.Job, i.Index, i.Attempt, status, reason, retryable, feedID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrFoloImportLost
	}
	_, err = tx.ExecContext(ctx, `UPDATE folo_import_jobs SET finished_at=NOW() WHERE id=$1 AND finished_at IS NULL
   AND NOT EXISTS(SELECT 1 FROM folo_import_items WHERE job_id=$1 AND status IN ('pending','fetching','retrying'))`, i.Job)
	return err
}

func (s *Storage) FinishFoloImport(ctx context.Context, i *FoloImportItem, status, reason string, retryable bool, feedID *int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockFoloJob(ctx, tx, i.User, i.Job); err != nil {
		return err
	}
	if err = finishFoloImport(ctx, tx, i, status, reason, retryable, feedID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Storage) CancelFoloImport(ctx context.Context, user int64, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockFoloJob(ctx, tx, user, id); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE folo_import_jobs SET canceled=true,finished_at=NOW() WHERE id=$1 AND finished_at IS NULL", id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE folo_import_items SET status='canceled',lease_until=NULL
    WHERE job_id=$1 AND status IN ('pending','fetching','retrying')`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
