// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/fetcher"
	feedhandler "miniflux.app/v2/internal/reader/handler"
	"miniflux.app/v2/internal/reader/subscription"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/validator"
)

type target struct {
	logical  *string
	instance *int64
	u        *url.URL
	scope    *rsshub.Scope
}
type feedChange struct {
	URL, FeedID                 string
	FeedIDs, FeedIDList         []string
	UserID                      string
	ListID                      string
	Title, Category             *string
	View                        *int
	IsPrivate, HideFromTimeline *bool
}

func (change feedChange) validate() error {
	if change.View != nil && (*change.View < -1 || *change.View > 5) || len(optional(change.Category)) > 200 ||
		len(optional(change.Title)) > 500 || len(change.FeedIDList) > 1000 || len(change.FeedIDs) > 1000 || change.ListID != "" {
		return bad(422, "Invalid feed request")
	}
	return nil
}
func (s *server) selected(ctx context.Context, user int64) (*storage.FoloHub, error) {
	selected, err := s.store.FoloSelectedHub(ctx, user)
	if err != nil || selected != nil {
		return selected, err
	}
	if base := os.Getenv("FOLO_RSSHUB_BASE_URL"); base != "" {
		return &storage.FoloHub{UserID: user, Base: base, Key: os.Getenv("FOLO_RSSHUB_ACCESS_KEY")}, nil
	}
	return nil, nil
}
func resolveHub(logical string, h *storage.FoloHub) (target, error) {
	if h == nil {
		return target{}, bad(422, "Select an RSSHub instance first")
	}
	base, err := rsshub.Base(h.Base)
	if err != nil {
		return target{}, bad(422, "Invalid RSSHub base URL")
	}
	scope, err := rsshub.InstanceScope(base, h.Key)
	if err != nil {
		return target{}, bad(422, err.Error())
	}
	u, err := rsshub.Resolve(logical, base)
	if err != nil {
		return target{}, bad(422, "Invalid RSSHub route")
	}
	out := target{logical: &logical, u: u, scope: scope}
	if h.ID != 0 {
		out.instance = &h.ID
	}
	return out, nil
}
func (s *server) target(ctx context.Context, user int64, input string) (target, error) {
	input = strings.TrimSpace(input)
	if strings.HasPrefix(strings.ToLower(input), rsshub.Prefix) {
		logical, err := rsshub.Logical(input)
		if err != nil {
			return target{}, bad(422, err.Error())
		}
		chosen, err := s.selected(ctx, user)
		if err != nil {
			return target{}, err
		}
		return resolveHub(logical, chosen)
	}
	u, err := rsshub.HTTPURL(input)
	if err != nil {
		return target{}, bad(422, err.Error())
	}
	hubs, err := s.store.FoloHubs(ctx, user)
	if err != nil {
		return target{}, err
	}
	if base := os.Getenv("FOLO_RSSHUB_BASE_URL"); base != "" {
		hubs = append(hubs, storage.FoloHub{Base: base, Key: os.Getenv("FOLO_RSSHUB_ACCESS_KEY")})
	}
	var match *storage.FoloHub
	var longest *url.URL
	for _, hub := range hubs {
		base, err := rsshub.Base(hub.Base)
		if err == nil && rsshub.Within(u, base) && strings.HasPrefix(u.EscapedPath(), base.Path) && u.Path != base.Path &&
			(longest == nil || len(base.Path) > len(longest.Path)) {
			longest, match = base, &hub
		}
	}
	if match != nil {
		route := strings.TrimPrefix(u.EscapedPath(), longest.Path)
		query := u.Query()
		query.Del("key")
		if q := query.Encode(); q != "" {
			route += "?" + q
		}
		logical, err := rsshub.Logical(rsshub.Prefix + route)
		if err != nil {
			return target{}, bad(422, err.Error())
		}
		return resolveHub(logical, match)
	}
	scope := rsshub.OrdinaryScope(u)
	if scope == nil && u.Port() != "" {
		return target{}, bad(422, "Feed port is not allowed")
	}
	return target{u: u, scope: scope}, nil
}

func feedModel(f *model.Feed, meta storage.FoloSubscription) obj {
	address := f.FeedURL
	if meta.Logical != nil {
		address = *meta.Logical
	}
	var errored any
	if f.ParsingErrorCount > 0 {
		errored = iso(f.CheckedAt)
	}
	return obj{"id": idOf(feedKind, f.ID), "type": "feed", "url": address, "title": f.Title, "description": nullString(f.Description),
		"siteUrl": nullString(f.SiteURL), "image": nil, "ownerUserId": nil, "owner": nil, "errorAt": errored, "errorMessage": nullString(f.ParsingErrorMsg)}
}
func subscriptionModel(f *model.Feed, meta storage.FoloSubscription) obj {
	var category any
	if f.Category != nil {
		category = f.Category.Title
	}
	stamp := meta.Created
	if stamp.IsZero() {
		stamp = f.CheckedAt
	}
	return obj{"feedId": idOf(feedKind, f.ID), "userId": idOf(userKind, f.UserID), "title": meta.Label, "category": category,
		"view": meta.View, "isPrivate": meta.FeedID == 0 || meta.Private, "hideFromTimeline": f.HideGlobally, "createdAt": iso(stamp), "feeds": feedModel(f, meta)}
}
func (s *server) lookup(ctx context.Context, user int64, id, address string) (*model.Feed, storage.FoloSubscription, error) {
	var empty storage.FoloSubscription
	maps, err := s.store.FoloSubscriptions(ctx, user)
	if err != nil {
		return nil, empty, err
	}
	if id != "" {
		n, err := readID(feedKind, id)
		if err != nil {
			return nil, empty, err
		}
		f, err := s.store.FeedByID(user, n)
		return f, maps[n], err
	}
	if address == "" {
		return nil, empty, bad(422, "Feed ID or URL is required")
	}
	if strings.HasPrefix(strings.ToLower(address), rsshub.Prefix) {
		logical, err := rsshub.Logical(address)
		if err != nil {
			return nil, empty, bad(422, err.Error())
		}
		for _, meta := range maps {
			if meta.Logical != nil && *meta.Logical == logical {
				f, err := s.store.FeedByID(user, meta.FeedID)
				return f, meta, err
			}
		}
		return nil, empty, nil
	}
	t, err := s.target(ctx, user, address)
	if err != nil {
		return nil, empty, err
	}
	rows, err := s.store.Feeds(user)
	if err != nil {
		return nil, empty, err
	}
	for _, f := range rows {
		meta := maps[f.ID]
		if f.FeedURL == t.u.String() || t.logical != nil && meta.Logical != nil && *t.logical == *meta.Logical {
			return f, meta, nil
		}
	}
	return nil, empty, nil
}
func (s *server) category(user int64, name *string) (*model.Category, error) {
	if name == nil || strings.TrimSpace(*name) == "" {
		return s.store.FirstCategory(user)
	}
	clean := strings.TrimSpace(*name)
	group, err := s.store.CategoryByTitle(user, clean)
	if err != nil || group != nil {
		return group, err
	}
	return s.store.CreateCategory(user, &model.CategoryCreationRequest{Title: clean})
}
func feedFailure(err *locale.LocalizedErrorWrapper) error {
	if err == nil {
		return nil
	}
	original := err.Error()
	var network net.Error
	if errors.As(original, &network) && network.Timeout() {
		return bad(504, "Feed request timed out")
	}
	if errors.Is(original, fetcher.ErrPrivateNetworkHost) || errors.Is(original, fetcher.ErrFoloScope) {
		return bad(422, "Feed destination is not allowed")
	}
	return bad(502, "Miniflux could not fetch or parse the feed")
}
func (s *server) subscribe(ctx context.Context, user int64, input feedChange) (*model.Feed, storage.FoloSubscription, bool, error) {
	var meta storage.FoloSubscription
	if err := input.validate(); err != nil {
		return nil, meta, false, err
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	existing, known, err := s.lookup(ctx, user, "", input.URL)
	if err != nil {
		return nil, meta, false, err
	}
	if existing != nil {
		return existing, known, false, nil
	}
	rows, err := s.store.Feeds(user)
	if err != nil {
		return nil, meta, false, err
	}
	if len(rows) >= s.quota {
		return nil, meta, false, bad(409, "Local subscription quota reached")
	}
	target, err := s.target(ctx, user, input.URL)
	if err != nil {
		return nil, meta, false, err
	}
	category, err := s.category(user, input.Category)
	if err != nil {
		return nil, meta, false, err
	}
	if category == nil {
		return nil, meta, false, bad(422, "Create a Miniflux category first")
	}
	modelInput := &model.FeedCreationRequest{FeedURL: target.u.String(), CategoryID: category.ID}
	if input.HideFromTimeline != nil {
		modelInput.HideGlobally = *input.HideFromTimeline
	}
	if err := validator.ValidateFeedCreation(s.store, user, modelInput); err != nil {
		return nil, meta, false, bad(422, "Invalid feed URL or category")
	}
	f, feedErr := feedhandler.CreateFeedWithFoloScope(s.store, user, modelInput, target.scope)
	if feedErr != nil {
		return nil, meta, false, feedFailure(feedErr)
	}
	meta = storage.FoloSubscription{FeedID: f.ID, UserID: user, Logical: target.logical, InstanceID: target.instance, Label: input.Title,
		Private: input.IsPrivate == nil || *input.IsPrivate}
	if input.View != nil {
		meta.View = *input.View
	}
	if err = s.store.PutFoloSubscription(ctx, meta); err != nil {
		if cleanup := s.store.RemoveFeed(user, f.ID); cleanup != nil {
			return nil, meta, false, errors.Join(err, cleanup)
		}
		return nil, meta, false, err
	}
	f.Category = category
	return f, meta, true, nil
}
func (s *server) discovery(ctx context.Context, user int64, address string) ([]obj, error) {
	t, err := s.target(ctx, user, address)
	if err != nil {
		return nil, err
	}
	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder().WithTimeout(config.Opts.HTTPClientTimeout()).
		WithFoloScope(t.scope).WithUserAgent("", config.Opts.HTTPClientUserAgent()))
	matches, upstream := finder.FindSubscriptions(t.u.String(), "", "")
	if upstream != nil {
		return nil, feedFailure(upstream)
	}
	out := make([]obj, 0, len(matches))
	for _, item := range matches {
		public := item.URL
		if t.logical != nil {
			public = *t.logical
		}
		if t.logical == nil && len(matches) == 1 && item.URL == t.u.String() {
			public = address
		}
		out = append(out, obj{"id": "", "type": "feed", "title": item.Title, "url": public, "siteUrl": nil, "description": nil, "image": nil})
	}
	return out, nil
}

func (s *server) registerFeeds() {
	s.add("GET /subscriptions", true, func(w http.ResponseWriter, r *http.Request) error {
		user := uid(r)
		if requested := r.URL.Query().Get("userId"); requested != "" && requested != idOf(userKind, user) {
			return bad(404, "User not found")
		}
		view, err := integer(r, "view", -1, -1, 5)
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
		out := []obj{}
		for _, f := range rows {
			if view < 0 || maps[f.ID].View == view {
				out = append(out, subscriptionModel(f, maps[f.ID]))
			}
		}
		return data(w, out)
	})
	s.add("POST /subscriptions", true, func(w http.ResponseWriter, r *http.Request) error {
		var change feedChange
		if err := decode(w, r, &change); err != nil {
			return err
		}
		if change.URL == "" {
			return bad(422, "Feed URL required")
		}
		f, meta, _, err := s.subscribe(r.Context(), uid(r), change)
		if err != nil {
			return err
		}
		counts, err := s.store.FetchCounters(uid(r))
		if err != nil {
			return err
		}
		return wire(w, obj{"code": 0, "feed": feedModel(f, meta), "list": nil, "unread": map[string]int{idOf(feedKind, f.ID): counts.UnreadCounters[f.ID]}})
	})
	for _, pattern := range []string{"PATCH /subscriptions", "PATCH /subscriptions/batch"} {
		s.add(pattern, true, func(w http.ResponseWriter, r *http.Request) error {
			var change feedChange
			if err := decode(w, r, &change); err != nil {
				return err
			}
			if err := change.validate(); err != nil {
				return err
			}
			ids := change.FeedIDs
			if change.FeedID != "" {
				ids = []string{change.FeedID}
			}
			if len(ids) == 0 {
				return bad(422, "Feed ID required")
			}
			for _, id := range ids {
				if err := s.updateFeed(r.Context(), uid(r), id, change); err != nil {
					return err
				}
			}
			return success(w)
		})
	}
	s.add("DELETE /subscriptions", true, func(w http.ResponseWriter, r *http.Request) error {
		var change feedChange
		if err := decode(w, r, &change); err != nil {
			return err
		}
		if err := change.validate(); err != nil {
			return err
		}
		ids := change.FeedIDList
		if change.FeedID != "" {
			ids = []string{change.FeedID}
		} else if len(ids) == 0 && change.URL != "" {
			f, _, err := s.lookup(r.Context(), uid(r), "", change.URL)
			if err != nil {
				return err
			}
			if f != nil {
				ids = []string{idOf(feedKind, f.ID)}
			}
		}
		for _, id := range ids {
			n, err := readID(feedKind, id)
			if err != nil {
				return err
			}
			if err = s.store.RemoveFeed(uid(r), n); err != nil {
				return err
			}
		}
		return success(w)
	})
	s.add("GET /feeds", true, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit, err := integer(r, "entriesLimit", 4, 1, 12)
		if err != nil {
			return err
		}
		f, meta, err := s.lookup(r.Context(), uid(r), q.Get("id"), q.Get("url"))
		if err != nil {
			return err
		}
		if f == nil && q.Get("url") != "" {
			matches, err := s.discovery(r.Context(), uid(r), q.Get("url"))
			if err != nil {
				return err
			}
			if len(matches) == 0 {
				return bad(404, "Feed not found")
			}
			return data(w, obj{"feed": matches[0], "entries": []obj{}, "readCount": 0, "subscriptionCount": 0})
		}
		if f == nil {
			return bad(404, "Feed not found")
		}
		entries, err := s.store.NewEntryQueryBuilder(uid(r)).WithFeedID(f.ID).WithoutContent().
			WithSorting("published_at", "desc").WithLimit(limit).GetEntries()
		if err != nil {
			return err
		}
		preview := []obj{}
		for _, entry := range entries {
			preview = append(preview, entryModel(entry, false))
		}
		return data(w, obj{"feed": feedModel(f, meta), "entries": preview, "subscription": subscriptionModel(f, meta), "readCount": f.ReadCount, "subscriptionCount": 1})
	})
	s.add("GET /feeds/refresh", true, func(w http.ResponseWriter, r *http.Request) error {
		id, err := readID(feedKind, r.URL.Query().Get("id"))
		if err != nil {
			return err
		}
		f, err := s.store.FeedByID(uid(r), id)
		if err != nil {
			return err
		}
		if f == nil {
			return bad(404, "Feed not found")
		}
		if err := feedFailure(feedhandler.RefreshFeed(s.store, uid(r), id, false)); err != nil {
			return err
		}
		return success(w)
	})
	s.add("GET /categories", true, func(w http.ResponseWriter, r *http.Request) error {
		categories, err := s.store.Categories(uid(r))
		if err != nil {
			return err
		}
		names := []string{}
		for _, category := range categories {
			names = append(names, category.Title)
		}
		return data(w, names)
	})
	s.add("POST /discover", true, func(w http.ResponseWriter, r *http.Request) error {
		var req struct{ Keyword, Target string }
		if err := decode(w, r, &req); err != nil {
			return err
		}
		out := []obj{}
		if req.Target == "lists" {
			return data(w, out)
		}
		if _, err := rsshub.HTTPURL(req.Keyword); err == nil || strings.HasPrefix(req.Keyword, rsshub.Prefix) {
			matches, err := s.discovery(r.Context(), uid(r), req.Keyword)
			if err != nil {
				return err
			}
			for _, item := range matches {
				out = append(out, obj{"feed": item})
			}
		} else {
			maps, err := s.store.FoloSubscriptions(r.Context(), uid(r))
			if err != nil {
				return err
			}
			rows, err := s.store.Feeds(uid(r))
			if err != nil {
				return err
			}
			for _, f := range rows {
				if strings.Contains(strings.ToLower(f.Title), strings.ToLower(req.Keyword)) {
					out = append(out, obj{"feed": feedModel(f, maps[f.ID])})
				}
			}
		}
		return data(w, out)
	})
}
func (s *server) updateFeed(ctx context.Context, user int64, id string, req feedChange) error {
	f, meta, err := s.lookup(ctx, user, id, "")
	if err != nil {
		return err
	}
	if f == nil {
		return bad(404, "Feed not found")
	}
	if meta.FeedID == 0 {
		meta = storage.FoloSubscription{FeedID: f.ID, UserID: user, Private: true}
	}
	if req.Title != nil {
		meta.Label = req.Title
	}
	if req.View != nil {
		meta.View = *req.View
	}
	if req.IsPrivate != nil {
		meta.Private = *req.IsPrivate
	}
	nativeChanged := false
	if req.Category != nil {
		category, err := s.category(user, req.Category)
		if err != nil {
			return err
		}
		if category == nil {
			return bad(422, "Category unavailable")
		}
		f.Category = category
		nativeChanged = true
	}
	if req.HideFromTimeline != nil {
		f.HideGlobally = *req.HideFromTimeline
		nativeChanged = true
	}
	if nativeChanged {
		if err := s.store.UpdateFeed(f); err != nil {
			return err
		}
	}
	return s.store.PutFoloSubscription(ctx, meta)
}
