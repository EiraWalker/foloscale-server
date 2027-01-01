// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
)

var requestKeyPattern = regexp.MustCompile("^[A-Za-z0-9_-]{12,100}$")

func (s *server) importUpload(w http.ResponseWriter, r *http.Request) ([]storage.FoloImportItem, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		return nil, bad(422, "Expected an OPML upload of at most 1 MiB")
	}
	defer r.MultipartForm.RemoveAll()
	file, _, err := r.FormFile("file")
	if err != nil {
		return nil, bad(422, "OPML file required")
	}
	defer file.Close()
	items, err := readOPML(xml.NewDecoder(file), idOf(userKind, uid(r)))
	if err != nil {
		return nil, err
	}
	var selected map[string]bool
	if raw := r.FormValue("items"); raw != "" {
		var urls []string
		if json.Unmarshal([]byte(raw), &urls) != nil || len(urls) > 500 {
			return nil, bad(422, "Invalid OPML selection")
		}
		selected = make(map[string]bool, len(urls))
		for _, u := range urls {
			selected[u] = true
		}
	}
	out := make([]storage.FoloImportItem, 0, len(items))
	for _, i := range items {
		if selected != nil && !selected[i.URL] {
			continue
		}
		url, host := i.URL, "invalid"
		if logical, err := rsshub.Logical(url); err == nil {
			url, host = logical, "rsshub"
		} else if u, err := rsshub.HTTPURL(url); err == nil {
			host = u.Hostname()
			if _, ok := rsshub.PublicLogical(u); ok {
				host = "rsshub"
			}
		} else {
			// Keep only a safe label for invalid addresses that may include credentials.
			url = ""
		}
		out = append(out, storage.FoloImportItem{URL: url, Host: host, Title: i.Title, Category: i.Category, View: i.View, Private: i.Private, Hidden: i.Hidden})
	}
	return out, nil
}

func importBeginError(err error) error {
	switch {
	case errors.Is(err, storage.ErrFoloImportBusy):
		return bad(409, "An OPML import is already running")
	case errors.Is(err, storage.ErrFoloImportEmpty):
		return bad(422, "No subscriptions selected")
	default:
		return err
	}
}

func (s *server) registerImportJobs() {
	const path = "/subscriptions/import/jobs"
	s.add("POST "+path, true, func(w http.ResponseWriter, r *http.Request) error {
		items, err := s.importUpload(w, r)
		if err != nil {
			return err
		}
		key := r.FormValue("requestId")
		if !requestKeyPattern.MatchString(key) {
			return bad(422, "Invalid import request ID")
		}
		id, err := s.store.StartFoloImport(r.Context(), uid(r), key, items)
		if err != nil {
			return importBeginError(err)
		}
		return acceptedImport(w, id)
	})
	s.add("GET "+path, true, func(w http.ResponseWriter, r *http.Request) error {
		job, err := s.store.FoloImport(r.Context(), uid(r), "")
		if err != nil {
			return err
		}
		if job == nil {
			return data(w, nil)
		}
		return data(w, wireImport(job))
	})
	s.add("GET "+path+"/{job}", true, func(w http.ResponseWriter, r *http.Request) error {
		job, err := s.findImport(r)
		if err != nil {
			return err
		}
		return data(w, wireImport(job))
	})
	s.add("POST "+path+"/{job}/cancel", true, func(w http.ResponseWriter, r *http.Request) error {
		err := s.store.CancelFoloImport(r.Context(), uid(r), r.PathValue("job"))
		if errors.Is(err, sql.ErrNoRows) {
			return bad(404, "Import job not found")
		}
		if err != nil {
			return err
		}
		return success(w)
	})
	s.add("POST "+path+"/{job}/retry", true, func(w http.ResponseWriter, r *http.Request) error {
		job, err := s.findImport(r)
		if err != nil {
			return err
		}
		var input struct{ RequestID string }
		if err = decode(w, r, &input); err != nil {
			return err
		}
		if !requestKeyPattern.MatchString(input.RequestID) {
			return bad(422, "Invalid import request ID")
		}
		if job.Finished == nil {
			return bad(409, "Wait for the current import to finish")
		}
		var items []storage.FoloImportItem
		for _, i := range job.Items {
			if i.Status == "failed" && i.Retryable {
				items = append(items, i)
			}
		}
		id, err := s.store.StartFoloImport(r.Context(), uid(r), job.ID+":"+input.RequestID, items)
		if err != nil {
			return importBeginError(err)
		}
		return acceptedImport(w, id)
	})
}

func acceptedImport(w http.ResponseWriter, id string) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	return data(w, obj{"jobId": id})
}

func (s *server) findImport(r *http.Request) (*storage.FoloImportJob, error) {
	job, err := s.store.FoloImport(r.Context(), uid(r), r.PathValue("job"))
	if err == nil && job == nil {
		err = bad(404, "Import job not found")
	}
	return job, err
}

func wireImport(job *storage.FoloImportJob) obj {
	counts := map[string]int{"pending": 0, "fetching": 0, "retrying": 0, "succeeded": 0, "existing": 0, "failed": 0, "canceled": 0}
	failures := []obj{}
	for _, i := range job.Items {
		counts[i.Status]++
		if i.Status == "failed" {
			failures = append(failures, obj{"position": i.Index, "url": importDisplayURL(i.URL), "title": i.Title, "reason": i.Reason, "retryable": i.Retryable})
		}
	}
	processed := counts["succeeded"] + counts["existing"] + counts["failed"] + counts["canceled"]
	return obj{"jobId": job.ID, "finished": job.Finished != nil, "canceled": job.Canceled,
		"total": len(job.Items), "processed": processed, "counts": counts, "failures": failures}
}

func importDisplayURL(value string) string {
	u, err := url.Parse(value)
	if err != nil {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.User = "", "", "", nil
	u.ForceQuery = false
	return u.String()
}

func (s *server) runImports(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	var workersDone sync.WaitGroup
	workers := fetcher.BoundedEnv("FOLO_IMPORT_WORKERS", 4, 16)
	for range workers {
		workersDone.Add(1)
		go func() {
			defer workersDone.Done()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for ctx.Err() == nil {
				claim, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, err := s.store.ClaimFoloImport(claim, workers, fetcher.FeedHostLimit())
				cancel()
				if item != nil && err == nil {
					s.runImportItem(ctx, item)
					continue
				}
				if err != nil && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
					// Schema upgrades and transient DB errors must not leak diagnostics or spin.
					if strings.Contains(err.Error(), "database is closed") {
						return
					}
					select {
					case <-ctx.Done():
						return
					case <-time.After(2 * time.Second):
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	go func() { workersDone.Wait(); close(done) }()
	return done
}

func (s *server) runImportItem(parent context.Context, item *storage.FoloImportItem) {
	parent = fetcher.WithImportTrace(parent, item.Job, item.Index)
	ctx, cancel := context.WithTimeout(parent, 70*time.Second)
	defer cancel()
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				probe, stop := context.WithTimeout(ctx, time.Second)
				held := s.store.FoloImportHeld(probe, item)
				stop()
				if !held {
					cancel()
					return
				}
			}
		}
	}()
	var err error
	if item.Attempt > 3 {
		err = fetcher.FeedFailure{Code: "interrupted", Retryable: true}
	} else {
		_, _, _, err = s.subscribeImport(ctx, item.User, feedChange{URL: item.URL, Title: item.Title, Category: item.Category, View: &item.View, IsPrivate: item.Private, HideFromTimeline: item.Hidden}, item)
	}
	if err == nil || parent.Err() != nil || errors.Is(err, storage.ErrFoloImportLost) {
		return
	}
	reason := importFailure(err)
	save, stop := context.WithTimeout(parent, 12*time.Second)
	defer stop()
	if err = s.store.FinishFoloImport(save, item, "failed", reason.Code, reason.Retryable, nil); err != nil && !errors.Is(err, storage.ErrFoloImportLost) {
		slog.Warn("OPML item completion deferred", "error_type", errorKind(err))
	}
}

func importFailure(err error) fetcher.FeedFailure {
	var failure fetcher.FeedFailure
	var p problem
	switch {
	case errors.As(err, &failure):
		return failure
	case errors.Is(err, storage.ErrFoloQuota):
		return fetcher.FeedFailure{Code: "quota"}
	case errors.Is(err, storage.ErrFoloCategory):
		return fetcher.FeedFailure{Code: "category"}
	case errors.Is(err, context.DeadlineExceeded):
		return fetcher.FeedFailure{Code: "timeout", Retryable: true}
	case errors.As(err, &p):
		if p.status == 422 {
			return fetcher.FeedFailure{Code: "invalid_feed"}
		}
		return fetcher.FeedFailure{Code: "upstream", Retryable: p.status >= 500}
	default:
		return fetcher.FeedFailure{Code: "storage", Retryable: true}
	}
}
