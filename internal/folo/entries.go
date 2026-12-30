// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

type entryQuery struct {
	FeedID                                                      string
	FeedIDList                                                  []string
	View                                                        *int
	Read, IsCollection, IsArchived, WithContent, ExcludePrivate boolPointer
	PublishedAfter, PublishedBefore, SortOrder                  string
	Limit                                                       int
}
type boolPointer = *bool

func yes(v *bool) bool { return v != nil && *v }
func entryModel(e *model.Entry, content bool) obj {
	out := obj{"id": idOf(entryKind, e.ID), "title": nullString(e.Title), "url": nullString(e.URL), "author": nullString(e.Author),
		"description": nil, "publishedAt": iso(e.Date), "insertedAt": iso(e.CreatedAt), "authorUrl": nil, "authorAvatar": nil,
		"media": []any{}, "categories": e.Tags, "attachments": []any{}, "language": nullString(e.Language), "guid": e.Hash}
	if content {
		out["content"] = nullString(e.Content)
	}
	return out
}
func parseTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	stamp, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, bad(422, "Invalid timestamp")
	}
	return stamp, nil
}
func (s *server) nativeEntry(r *http.Request, id string) (*model.Entry, error) {
	n, err := readID(entryKind, id)
	if err != nil {
		return nil, err
	}
	return s.store.NewEntryQueryBuilder(uid(r)).WithEntryIDs(n).GetEntry()
}
func (s *server) mustEntry(r *http.Request, id string) (*model.Entry, error) {
	e, err := s.nativeEntry(r, id)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, bad(404, "Entry not found")
	}
	return e, nil
}

func queryBuilder(store *storage.Storage, user int64, q entryQuery) (*storage.EntryQueryBuilder, error) {
	b := store.NewEntryQueryBuilder(user)
	if q.Limit < 0 || q.Limit > 100 || len(q.FeedIDList) > 1000 || q.View != nil && (*q.View < -1 || *q.View > 5) {
		return nil, bad(422, "Invalid timeline filters")
	}
	if q.Read != nil {
		status := model.EntryStatusUnread
		if *q.Read {
			status = model.EntryStatusRead
		}
		b.WithStatuses(status)
	}
	if yes(q.IsCollection) {
		b.WithStarred(true)
	}
	if q.FeedID != "" {
		id, err := readID(feedKind, q.FeedID)
		if err != nil {
			return nil, err
		}
		b.WithFeedID(id)
	} else if q.FeedIDList == nil && !yes(q.IsCollection) {
		b.WithGloballyVisible()
	}
	after, err := parseTime(q.PublishedAfter)
	if err != nil {
		return nil, err
	}
	before, err := parseTime(q.PublishedBefore)
	if err != nil {
		return nil, err
	}
	order := "published_at"
	if yes(q.IsCollection) {
		order = "changed_at"
	}
	if !after.IsZero() {
		if yes(q.IsCollection) {
			b.BeforeChangedDate(after)
		} else {
			b.BeforePublishedDate(after)
		}
	}
	if !before.IsZero() {
		if yes(q.IsCollection) {
			b.AfterChangedDate(before)
		} else {
			b.AfterPublishedDate(before)
		}
	}
	direction := q.SortOrder
	if direction == "" {
		direction = "desc"
	}
	if direction != "asc" && direction != "desc" {
		return nil, bad(422, "Invalid sorting direction")
	}
	b.WithSorting(order, direction).WithSorting("id", "desc")
	if !yes(q.WithContent) {
		b.WithoutContent()
	}
	return b, nil
}
func visibleFeeds(values []string) (map[int64]bool, error) {
	if values == nil {
		return nil, nil
	}
	out := make(map[int64]bool, len(values))
	for _, value := range values {
		id, err := readID(feedKind, value)
		if err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, nil
}
func entryAllowed(q entryQuery, allowed map[int64]bool, meta storage.FoloSubscription, entry *model.Entry) bool {
	return (allowed == nil || allowed[entry.FeedID]) && (q.View == nil || *q.View < 0 || *q.View == meta.View || yes(q.IsCollection)) &&
		(!yes(q.ExcludePrivate) || meta.FeedID != 0 && !meta.Private)
}
func entryTime(e *model.Entry, collection bool) time.Time {
	if collection {
		return e.ChangedAt
	}
	return e.Date
}
func (s *server) timeline(w http.ResponseWriter, r *http.Request) error {
	var q entryQuery
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if yes(q.IsArchived) {
		return data(w, []obj{})
	}
	user := uid(r)
	builder, err := queryBuilder(s.store, user, q)
	if err != nil {
		return err
	}
	allowed, err := visibleFeeds(q.FeedIDList)
	if err != nil {
		return err
	}
	maps, err := s.store.FoloSubscriptions(r.Context(), user)
	if err != nil {
		return err
	}
	rows, err := s.store.Feeds(user)
	if err != nil {
		return err
	}
	feeds := make(map[int64]*model.Feed, len(rows))
	for _, feed := range rows {
		feeds[feed.ID] = feed
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	out := []obj{}
	var boundary time.Time
	for offset := 0; ; offset += model.MaxEntryLimit {
		records, err := builder.WithLimit(model.MaxEntryLimit).WithOffset(offset).GetEntries()
		if err != nil {
			return err
		}
		for _, entry := range records {
			meta := maps[entry.FeedID]
			feed := feeds[entry.FeedID]
			if feed == nil || !entryAllowed(q, allowed, meta, entry) {
				continue
			}
			stamp := entryTime(entry, yes(q.IsCollection))
			if len(out) >= q.Limit && !stamp.Equal(boundary) {
				return data(w, out)
			}
			item := obj{"feeds": feedModel(feed, meta), "entries": entryModel(entry, yes(q.WithContent)), "view": meta.View,
				"read": entry.Status == model.EntryStatusRead, "from": []string{idOf(feedKind, feed.ID)}}
			if entry.Starred {
				item["collections"] = obj{"createdAt": iso(entry.ChangedAt)}
			}
			out = append(out, item)
			if len(out) == q.Limit {
				boundary = stamp
			}
		}
		if len(records) < model.MaxEntryLimit {
			break
		}
	}
	return data(w, out)
}
func (s *server) readCounts(r *http.Request, view int) (map[string]int, error) {
	user := uid(r)
	counts, err := s.store.FetchCounters(user)
	if err != nil {
		return nil, err
	}
	maps, err := s.store.FoloSubscriptions(r.Context(), user)
	if err != nil {
		return nil, err
	}
	feeds, err := s.store.Feeds(user)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, feed := range feeds {
		if view < 0 || maps[feed.ID].View == view {
			out[idOf(feedKind, feed.ID)] = counts.UnreadCounters[feed.ID]
		}
	}
	return out, nil
}

type readMutation struct {
	EntryIDs []string
	EntryID  string
	IsInbox  bool
}

func (s *server) mark(w http.ResponseWriter, r *http.Request, status string) error {
	var req readMutation
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if req.IsInbox {
		return bad(422, "Inbox is unavailable")
	}
	values := req.EntryIDs
	if status == model.EntryStatusUnread {
		values = []string{req.EntryID}
	}
	if len(values) == 0 || len(values) > 1000 {
		return bad(422, "Invalid entry selection")
	}
	ids := make([]int64, 0, len(values))
	for _, value := range values {
		e, err := s.mustEntry(r, value)
		if err != nil {
			return err
		}
		ids = append(ids, e.ID)
	}
	if err := s.store.SetEntriesStatus(uid(r), ids, status); err != nil {
		return err
	}
	return success(w)
}

func (s *server) registerEntries() {
	s.add("POST /entries", true, s.timeline)
	s.add("GET /entries", true, func(w http.ResponseWriter, r *http.Request) error {
		entry, err := s.nativeEntry(r, r.URL.Query().Get("id"))
		if err != nil {
			return err
		}
		if entry == nil {
			return data(w, nil)
		}
		f, meta, err := s.lookup(r.Context(), uid(r), idOf(feedKind, entry.FeedID), "")
		if err != nil {
			return err
		}
		if f == nil {
			return data(w, nil)
		}
		return data(w, obj{"entries": entryModel(entry, true), "feeds": feedModel(f, meta)})
	})
	s.add("GET /entries/readability", true, func(w http.ResponseWriter, r *http.Request) error {
		entry, err := s.nativeEntry(r, r.URL.Query().Get("id"))
		if err != nil {
			return err
		}
		if entry == nil {
			return data(w, nil)
		}
		return data(w, obj{"content": entry.Content})
	})
	s.add("POST /entries/stream", true, func(w http.ResponseWriter, r *http.Request) error {
		var req struct{ IDs []string }
		if err := decode(w, r, &req); err != nil {
			return err
		}
		if len(req.IDs) > 100 {
			return bad(422, "Too many entry IDs")
		}
		ids := make([]int64, 0, len(req.IDs))
		for _, id := range req.IDs {
			n, err := readID(entryKind, id)
			if err != nil {
				return err
			}
			ids = append(ids, n)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		if len(ids) == 0 {
			return nil
		}
		rows, err := s.store.NewEntryQueryBuilder(uid(r)).WithEntryIDs(ids...).GetEntries()
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(w)
		for _, e := range rows {
			if err := encoder.Encode(obj{"id": idOf(entryKind, e.ID), "content": e.Content}); err != nil {
				return err
			}
		}
		return nil
	})
	s.add("GET /entries/check-new", true, func(w http.ResponseWriter, r *http.Request) error {
		stamp, err := strconv.ParseInt(r.URL.Query().Get("insertedAfter"), 10, 64)
		if err != nil || stamp < 0 || stamp > 8640000000000000 {
			return bad(422, "Invalid insertion cursor")
		}
		q := entryQuery{FeedID: r.URL.Query().Get("feedId"), FeedIDList: r.URL.Query()["feedIdList"]}
		view, err := integer(r, "view", -1, -1, 5)
		if err != nil {
			return err
		}
		q.View = &view
		if raw := r.URL.Query().Get("read"); raw != "" {
			value, err := strconv.ParseBool(raw)
			if err != nil {
				return bad(422, "Invalid read filter")
			}
			q.Read = &value
		}
		builder, err := queryBuilder(s.store, uid(r), q)
		if err != nil {
			return err
		}
		allowed, err := visibleFeeds(q.FeedIDList)
		if err != nil {
			return err
		}
		maps, err := s.store.FoloSubscriptions(r.Context(), uid(r))
		if err != nil {
			return err
		}
		builder.AfterCreatedDate(time.UnixMilli(stamp))
		for offset := 0; ; offset += model.MaxEntryLimit {
			entries, err := builder.WithLimit(model.MaxEntryLimit).WithOffset(offset).GetEntries()
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entryAllowed(q, allowed, maps[entry.FeedID], entry) {
					return data(w, obj{"has_new": true, "lastest_at": iso(entry.CreatedAt), "entry_id": idOf(entryKind, entry.ID)})
				}
			}
			if len(entries) < model.MaxEntryLimit {
				break
			}
		}
		return data(w, obj{"has_new": false})
	})
	s.add("POST /entries/preview", true, func(w http.ResponseWriter, r *http.Request) error {
		var req struct{ ID string }
		if err := decode(w, r, &req); err != nil {
			return err
		}
		e, err := s.mustEntry(r, req.ID)
		if err != nil {
			return err
		}
		preview := entryModel(e, true)
		preview["feedId"] = idOf(feedKind, e.FeedID)
		return data(w, preview)
	})
	s.add("GET /reads", true, func(w http.ResponseWriter, r *http.Request) error {
		view, err := integer(r, "view", -1, -1, 5)
		if err != nil {
			return err
		}
		counts, err := s.readCounts(r, view)
		if err != nil {
			return err
		}
		return data(w, counts)
	})
	s.add("GET /reads/total-count", true, func(w http.ResponseWriter, r *http.Request) error {
		counts, err := s.readCounts(r, -1)
		if err != nil {
			return err
		}
		total := 0
		for _, n := range counts {
			total += n
		}
		return data(w, obj{"count": total})
	})
	s.add("POST /reads", true, func(w http.ResponseWriter, r *http.Request) error { return s.mark(w, r, model.EntryStatusRead) })
	s.add("DELETE /reads", true, func(w http.ResponseWriter, r *http.Request) error { return s.mark(w, r, model.EntryStatusUnread) })
	s.add("POST /reads/all", true, s.readAll)
	s.add("GET /collections", true, func(w http.ResponseWriter, r *http.Request) error {
		e, err := s.nativeEntry(r, r.URL.Query().Get("entryId"))
		if err != nil {
			return err
		}
		return data(w, e != nil && e.Starred)
	})
	for _, verb := range []string{"POST", "DELETE"} {
		s.add(verb+" /collections", true, func(w http.ResponseWriter, r *http.Request) error {
			var req struct{ EntryID string }
			if err := decode(w, r, &req); err != nil {
				return err
			}
			e, err := s.mustEntry(r, req.EntryID)
			if err != nil {
				return err
			}
			if err = s.store.SetEntriesStarredState(uid(r), []int64{e.ID}, verb == "POST"); err != nil {
				return err
			}
			return success(w)
		})
	}
}
func (s *server) readAll(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		entryQuery
		ListID, InboxID                    string
		StartTime, EndTime, InsertedBefore int64
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if req.InboxID != "" || req.ListID != "" {
		return bad(422, "Unsupported read scope")
	}
	unread := false
	req.Read = &unread
	uid := uid(r)
	builder, err := queryBuilder(s.store, uid, req.entryQuery)
	if err != nil {
		return err
	}
	if req.StartTime > 0 {
		builder.AfterPublishedDate(time.UnixMilli(req.StartTime))
	}
	if req.EndTime > 0 {
		builder.BeforePublishedDate(time.UnixMilli(req.EndTime))
	}
	allowed, err := visibleFeeds(req.FeedIDList)
	if err != nil {
		return err
	}
	maps, err := s.store.FoloSubscriptions(r.Context(), uid)
	if err != nil {
		return err
	}
	out := map[string]int{}
	for offset := 0; ; {
		rows, err := builder.WithLimit(model.MaxEntryLimit).WithOffset(offset).GetEntries()
		if err != nil {
			return err
		}
		ids := []int64{}
		for _, entry := range rows {
			if entryAllowed(req.entryQuery, allowed, maps[entry.FeedID], entry) &&
				(req.InsertedBefore <= 0 || entry.CreatedAt.UnixMilli() <= req.InsertedBefore) {
				out[idOf(feedKind, entry.FeedID)]++
				ids = append(ids, entry.ID)
			}
		}
		if len(ids) > 0 {
			if err = s.store.SetEntriesStatus(uid, ids, model.EntryStatusRead); err != nil {
				return err
			}
		}
		if len(rows) < model.MaxEntryLimit {
			break
		}
		offset += len(rows) - len(ids)
	}
	return data(w, obj{"read": out})
}

func isLogical(address string) bool { return strings.HasPrefix(strings.ToLower(address), "rsshub://") }
