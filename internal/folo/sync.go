// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

const maxSyncID = 1<<53 - 1

func (s *server) registerSync() {
	s.add("GET /sync/state", true, func(w http.ResponseWriter, r *http.Request) error {
		head, err := s.store.FoloSyncHead(r.Context(), uid(r))
		if err != nil {
			return err
		}
		return data(w, obj{"lastSyncId": head})
	})
	s.add("GET /sync/delta", true, s.syncDelta)
	s.add("GET /settings", true, s.getSettings)
	s.add("PATCH /settings/{tab}", true, s.patchSettings)
}

func (s *server) syncDelta(w http.ResponseWriter, r *http.Request) error {
	cursor, err := strconv.ParseInt(r.URL.Query().Get("lastSyncId"), 10, 64)
	if err != nil || cursor < 0 || cursor > maxSyncID {
		return bad(422, "Invalid lastSyncId")
	}
	limit, err := integer(r, "limit", 500, 1, 500)
	if err != nil {
		return err
	}
	page, err := s.store.FoloSyncDelta(r.Context(), uid(r), cursor, limit)
	if err != nil {
		return err
	}
	actions := make([]obj, 0, len(page.Actions))
	for _, action := range page.Actions {
		item, err := syncActionModel(action)
		if err != nil {
			return err
		}
		actions = append(actions, item)
	}
	return data(w, obj{"actions": actions, "lastSyncId": page.Head, "hasMore": page.HasMore, "reset": page.Reset})
}

func syncActionModel(action storage.FoloSyncAction) (obj, error) {
	var modelID any = action.ModelID
	var payload any = action.Payload
	var err error
	nativeID := int64(0)
	if action.ModelID != nil && action.Model != "setting" {
		nativeID, err = strconv.ParseInt(*action.ModelID, 10, 64)
		if err != nil {
			return nil, err
		}
	}
	switch action.Model {
	case "subscription":
		modelID = idOf(feedKind, nativeID)
		if len(action.Payload) != 0 {
			payload, err = syncSubscription(action.Action, action.Payload)
		}
	case "timeline":
		if action.Action == "U" {
			payload, err = syncRead(action.Payload)
		} else {
			modelID = idOf(feedKind, nativeID)
			payload, err = syncNewEntries(action.Payload, nativeID)
		}
	case "collection":
		entryID := idOf(entryKind, nativeID)
		modelID = entryID
		var raw struct {
			FeedID    int64
			View      int
			CreatedAt time.Time
		}
		err = json.Unmarshal(action.Payload, &raw)
		payload = obj{"entryId": entryID, "feedId": idOf(feedKind, raw.FeedID), "view": raw.View, "createdAt": iso(raw.CreatedAt)}
	}
	if err != nil {
		return nil, err
	}
	return obj{"id": action.ID, "model": action.Model, "modelId": modelID, "action": action.Action,
		"data": payload, "createdAt": iso(action.CreatedAt)}, nil
}

func syncRead(value json.RawMessage) (obj, error) {
	var raw struct {
		EntryIDs []int64
		Feeds    map[int64]int
		Read     bool
	}
	if err := json.Unmarshal(value, &raw); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(raw.EntryIDs))
	for _, id := range raw.EntryIDs {
		ids = append(ids, idOf(entryKind, id))
	}
	return obj{"entryIds": ids, "read": raw.Read, "isInbox": false, "feeds": wireFeedCounts(raw.Feeds)}, nil
}

func syncNewEntries(value json.RawMessage, feedID int64) (obj, error) {
	var raw struct {
		Count, Unread     int
		LatestPublishedAt time.Time
	}
	if err := json.Unmarshal(value, &raw); err != nil {
		return nil, err
	}
	return obj{"feedId": idOf(feedKind, feedID), "count": raw.Count, "unread": raw.Unread,
		"latestPublishedAt": iso(raw.LatestPublishedAt), "from": []string{"feed"}}, nil
}

func syncSubscription(action string, value json.RawMessage) (obj, error) {
	var raw struct {
		FeedID, UserID                int64
		Title, URL, SiteURL, Category string
		Description, ErrorMessage     string
		ExternalIconID                string
		Label, Logical                *string
		InstanceID                    *int64
		View, ErrorCount              int
		Private, HideGlobally         bool
		SubscribedAt, CheckedAt       time.Time
	}
	if err := json.Unmarshal(value, &raw); err != nil {
		return nil, err
	}
	feed := &model.Feed{
		ID: raw.FeedID, UserID: raw.UserID, Title: raw.Title, FeedURL: raw.URL, SiteURL: raw.SiteURL,
		Description: raw.Description, CheckedAt: raw.CheckedAt, ParsingErrorCount: raw.ErrorCount,
		ParsingErrorMsg: raw.ErrorMessage, HideGlobally: raw.HideGlobally, Category: &model.Category{Title: raw.Category},
		Icon: &model.FeedIcon{ExternalIconID: raw.ExternalIconID},
	}
	meta := storage.FoloSubscription{FeedID: raw.FeedID, UserID: raw.UserID, Label: raw.Label,
		Logical: raw.Logical, InstanceID: raw.InstanceID, View: raw.View, Private: raw.Private, Created: raw.SubscribedAt}
	out := subscriptionModel(feed, meta)
	if action == "U" {
		return obj{"title": out["title"], "category": out["category"], "view": out["view"],
			"isPrivate": out["isPrivate"], "hideFromTimeline": out["hideFromTimeline"]}, nil
	}
	return out, nil
}

func wireFeedCounts(counts map[int64]int) map[string]int {
	out := make(map[string]int, len(counts))
	for id, n := range counts {
		out[idOf(feedKind, id)] = n
	}
	return out
}

func (s *server) syncAck(w http.ResponseWriter, r *http.Request, body obj) error {
	head, err := s.store.FoloSyncHead(r.Context(), uid(r))
	if err != nil {
		return err
	}
	body["code"] = 0
	body["lastSyncId"] = head
	return wire(w, body)
}
