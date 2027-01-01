// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"errors"
	"net/http"
	"strings"

	feedhandler "miniflux.app/v2/internal/reader/handler"
	"miniflux.app/v2/internal/storage"
)

func feedIDs(values []string) ([]int64, error) {
	if len(values) == 0 || len(values) > 1000 {
		return nil, bad(422, "Provide between 1 and 1000 feed IDs")
	}
	ids := make([]int64, 0, len(values))
	seen := make(map[int64]bool, len(values))
	for _, value := range values {
		id, err := readID(feedKind, value)
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

func managementError(err error) error {
	if errors.Is(err, storage.ErrFoloRSSHubFeedRequired) {
		return bad(422, "An RSSHub subscription is required to change its provider")
	}
	if errors.Is(err, storage.ErrFoloCategoryNotFound) {
		return bad(404, "Category not found in this view")
	}
	if errors.Is(err, storage.ErrFoloFeedNotFound) {
		return bad(404, "Feed not found")
	}
	return err
}

func (s *server) registerManagement() {
	s.add("PATCH /categories", true, func(w http.ResponseWriter, r *http.Request) error {
		var request struct {
			FeedIDList []string
			Category   string
			From, To   string
			View       *int
		}
		if err := decode(w, r, &request); err != nil {
			return err
		}
		if len(request.FeedIDList) != 0 {
			category := strings.TrimSpace(request.Category)
			if len(category) > 200 {
				return bad(422, "Category name is too long")
			}
			ids, err := feedIDs(request.FeedIDList)
			if err != nil {
				return err
			}
			if err := s.store.UpdateFoloFeeds(r.Context(), uid(r), ids, storage.FoloFeedProperties{Category: &category}); err != nil {
				return managementError(err)
			}
			return s.syncAck(w, r, obj{})
		}
		from, to := strings.TrimSpace(request.From), strings.TrimSpace(request.To)
		view := -1
		if request.View != nil {
			view = *request.View
		}
		if from == "" || to == "" || from == storage.FoloUncategorized || to == storage.FoloUncategorized ||
			len(from) > 200 || len(to) > 200 || view < -1 || view > 5 {
			return bad(422, "Enter a valid category name and view")
		}
		if err := s.store.RenameFoloCategory(r.Context(), uid(r), from, to, view); err != nil {
			return managementError(err)
		}
		return s.syncAck(w, r, obj{})
	})
	s.add("DELETE /categories", true, func(w http.ResponseWriter, r *http.Request) error {
		var request struct {
			FeedIDList          []string
			DeleteSubscriptions bool
		}
		if err := decode(w, r, &request); err != nil {
			return err
		}
		ids, err := feedIDs(request.FeedIDList)
		if err != nil {
			return err
		}
		if request.DeleteSubscriptions {
			err = s.store.DeleteFoloFeeds(r.Context(), uid(r), ids, true)
		} else {
			category := storage.FoloUncategorized
			err = s.store.UpdateFoloFeeds(r.Context(), uid(r), ids, storage.FoloFeedProperties{Category: &category, RemoveEmptyCategories: true})
		}
		if err != nil {
			return managementError(err)
		}
		return s.syncAck(w, r, obj{})
	})
	update := func(force bool) endpoint {
		return func(w http.ResponseWriter, r *http.Request) error {
			id, err := readID(feedKind, r.URL.Query().Get("id"))
			if err != nil {
				return err
			}
			if err := feedFailure(feedhandler.RefreshFeed(s.store, uid(r), id, force)); err != nil {
				return err
			}
			return s.syncAck(w, r, obj{})
		}
	}
	s.add("GET /feeds/refresh", true, update(false))
	s.add("GET /feeds/reset", true, update(true))
}
