// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/fetcher"
	feedhandler "miniflux.app/v2/internal/reader/handler"
	"miniflux.app/v2/internal/reader/parser"
	"miniflux.app/v2/internal/reader/sanitizer"
	"miniflux.app/v2/internal/reader/subscription"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
)

type target struct {
	u     *url.URL
	scope *rsshub.Scope
}
type feedChange struct {
	URL, FeedID, InstanceID     string
	ChangeInstance              bool `json:"-"`
	FeedIDs, FeedIDList         []string
	UserID                      string
	ListID                      string
	Title, Category             *string
	View                        *int
	IsPrivate, HideFromTimeline *bool
}

func (change *feedChange) UnmarshalJSON(body []byte) error {
	type fields feedChange
	var request struct {
		*fields
		Category   json.RawMessage
		InstanceID json.RawMessage
	}
	request.fields = (*fields)(change)
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	if request.InstanceID != nil {
		change.ChangeInstance = true
		if err := json.Unmarshal(request.InstanceID, &change.InstanceID); err != nil {
			return err
		}
	}
	if request.Category != nil {
		var category string
		if err := json.Unmarshal(request.Category, &category); err != nil {
			return err
		}
		category = strings.TrimSpace(category)
		change.Category = &category
	}
	return nil
}

func (change feedChange) validate() error {
	if change.View != nil && (*change.View < 0 || *change.View > 5) || len(optional(change.Category)) > 200 ||
		len(optional(change.Title)) > 500 || len(change.FeedIDList) > 1000 || len(change.FeedIDs) > 1000 || change.ListID != "" {
		return bad(422, "Invalid feed request")
	}
	return nil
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
	return target{u: u, scope: scope}, nil
}

func ordinaryFeedTarget(input string) (target, error) {
	u, err := rsshub.HTTPURL(input)
	if err != nil {
		return target{}, bad(422, err.Error())
	}
	scope := rsshub.OrdinaryScope(u)
	if scope == nil && u.Port() != "" {
		return target{}, bad(422, "Feed port is not allowed")
	}
	return target{u: u, scope: scope}, nil
}

func (s *server) rsshubAttempts(ctx context.Context, user int64, instance string) ([]storage.FoloHub, *int64, error) {
	order, err := s.store.FoloHubOrder(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	if instance != "" {
		for _, hub := range order {
			if hubID(hub) == instance {
				return storage.FoloHubAttempts(order, &hub.ID), &hub.ID, nil
			}
		}
		return nil, nil, bad(404, "RSSHub instance not found")
	}
	if len(order) == 0 {
		return nil, nil, bad(422, "Configure an RSSHub instance first")
	}
	return order, nil, nil
}

func rsshubProvider(hub storage.FoloHub) obj {
	return obj{"id": hubID(hub), "baseUrl": hub.Base}
}

func wireHubBinding(meta storage.FoloSubscription) any {
	if meta.Logical == nil || meta.InheritPrimary {
		return nil
	}
	if meta.InstanceID == nil {
		return "server"
	}
	return idOf(hubKind, *meta.InstanceID)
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
		"siteUrl": nullString(f.SiteURL), "rsshubInstanceId": wireHubBinding(meta), "image": feedIconURL(f), "ownerUserId": nil, "owner": nil, "errorAt": errored, "errorMessage": nullString(f.ParsingErrorMsg)}
}
func subscriptionModel(f *model.Feed, meta storage.FoloSubscription) obj {
	var category any
	if f.Category != nil && f.Category.Title != storage.FoloUncategorized {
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
	if isLogical(address) {
		logical, err := rsshub.Logical(address)
		if err != nil {
			return nil, empty, bad(422, err.Error())
		}
		var first storage.FoloSubscription
		for _, meta := range maps {
			if meta.Logical != nil && *meta.Logical == logical && (first.FeedID == 0 || meta.FeedID < first.FeedID) {
				first = meta
			}
		}
		if first.FeedID != 0 {
			f, err := s.store.FeedByID(user, first.FeedID)
			return f, first, err
		}
		return nil, empty, nil
	}
	t, err := ordinaryFeedTarget(address)
	if err != nil {
		return nil, empty, err
	}
	rows, err := s.store.Feeds(user)
	if err != nil {
		return nil, empty, err
	}
	for _, f := range rows {
		if f.FeedURL == t.u.String() {
			return f, maps[f.ID], nil
		}
	}
	return nil, empty, nil
}
func (s *server) category(user int64, name *string) (*model.Category, error) {
	clean := strings.TrimSpace(optional(name))
	if clean == "" {
		clean = storage.FoloUncategorized
	}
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
	if errors.Is(original, feedhandler.ErrRSSHubFetch) {
		return bad(502, original.Error())
	}
	if errors.Is(original, feedhandler.ErrRSSHubUnconfigured) {
		return bad(422, "Configure an RSSHub instance first")
	}
	var network net.Error
	if errors.As(original, &network) && network.Timeout() {
		return bad(504, "Feed request timed out")
	}
	if errors.Is(original, feedhandler.ErrFeedNotFound) {
		return bad(404, "Feed not found")
	}
	if errors.Is(original, feedhandler.ErrDuplicatedFeed) {
		return bad(409, "Already subscribed to this feed")
	}
	if errors.Is(original, fetcher.ErrPrivateNetworkHost) || errors.Is(original, fetcher.ErrFoloScope) {
		return bad(422, "Feed destination is not allowed")
	}
	switch err.TranslationKey() {
	case "error.http_not_authorized", "error.http_forbidden":
		return bad(422, "The feed server denied access. Check the feed credentials or RSSHub instance key.")
	case "error.http_resource_not_found":
		return bad(404, "The feed or RSSHub route does not exist on the selected server")
	case "error.http_too_many_requests":
		return bad(429, "The feed server is rate limiting requests. Try again later.")
	case "error.http_gateway_timeout", "error.network_timeout":
		return bad(504, "Feed request timed out")
	case "error.unable_to_parse_feed", "error.feed_format_not_detected", "error.unable_to_parse_html_document":
		return bad(422, "Miniflux could not recognize a feed at this address")
	}
	return bad(502, "Miniflux could not fetch or parse the feed")
}
func (s *server) subscribe(ctx context.Context, user int64, input feedChange) (*model.Feed, storage.FoloSubscription, bool, error) {
	feed, meta, created, err := s.subscribeImport(ctx, user, input, nil)
	if err == nil {
		return feed, meta, created, nil
	}
	var failure fetcher.FeedFailure
	switch {
	case errors.Is(err, storage.ErrFoloQuota):
		err = bad(409, "Local subscription quota reached")
	case errors.Is(err, storage.ErrFoloCategory), errors.Is(err, feedhandler.ErrRSSHubUnconfigured):
		err = bad(422, "Configure a category or RSSHub instance first")
	case errors.As(err, &failure):
		code := 502
		switch failure.Code {
		case "timeout":
			code = 504
		case "authentication", "invalid_feed", "destination_blocked":
			code = 422
		case "http_404", "http_410":
			code = 404
		case "rate_limited":
			code = 429
		}
		err = bad(code, failure.Code)
	}
	return feed, meta, created, err
}

func (s *server) subscribeImport(ctx context.Context, user int64, input feedChange, item *storage.FoloImportItem) (*model.Feed, storage.FoloSubscription, bool, error) {
	var meta storage.FoloSubscription
	if err := input.validate(); err != nil {
		return nil, meta, false, err
	}
	address := strings.TrimSpace(input.URL)
	raw := address
	public := false
	if u, err := rsshub.HTTPURL(address); err == nil {
		if logical, ok := rsshub.PublicLogical(u); ok {
			address, public = logical, true
		}
	}
	existing, known, err := s.lookup(ctx, user, "", address)
	if err != nil {
		return nil, meta, false, err
	}
	if existing != nil {
		if item != nil {
			if err = s.store.FinishFoloImport(ctx, item, "existing", "", false, &existing.ID); err != nil {
				return nil, meta, false, err
			}
		}
		return existing, known, false, nil
	}
	meta = storage.FoloSubscription{UserID: user, Label: input.Title, Private: input.IsPrivate == nil || *input.IsPrivate}
	if input.View != nil {
		meta.View = *input.View
	}
	request := &model.FeedCreationRequest{HideGlobally: input.HideFromTimeline != nil && *input.HideFromTimeline}
	retry := func() {
		if item != nil {
			s.store.FoloImportRetrying(ctx, item)
		}
	}
	var feed *model.Feed
	var aliases []string
	if isLogical(address) {
		logical, err := rsshub.Logical(address)
		if err != nil {
			return nil, meta, false, bad(422, "Invalid RSSHub URL")
		}
		attempts, binding, err := s.rsshubAttempts(ctx, user, input.InstanceID)
		if err != nil && !public {
			return nil, meta, false, err
		}
		if public && len(attempts) == 0 {
			if p, ok := err.(problem); !ok || p.status != 422 || input.InstanceID != "" {
				return nil, meta, false, err
			}
			attempts = []storage.FoloHub{{Base: rsshub.PublicBase}}
		}
		result, err := feedhandler.FetchRSSHubForImport(ctx, logical, attempts, retry)
		if err != nil {
			return nil, meta, false, err
		}
		meta.Logical, meta.InheritPrimary = &logical, binding == nil
		if binding != nil && *binding > 0 {
			meta.InstanceID = binding
		}
		feed = result.Feed
		publicBase, _ := rsshub.Base(rsshub.PublicBase)
		if canonical, err := rsshub.Resolve(logical, publicBase); err == nil {
			aliases = append(aliases, canonical.String())
		}
		if public {
			aliases = append(aliases, raw)
		}
		feedhandler.PrepareFoloRSSHub(s.store, user, request, feed)
	} else {
		if input.InstanceID != "" {
			return nil, meta, false, bad(422, "An RSSHub URL is required to select an instance")
		}
		destination, err := ordinaryFeedTarget(address)
		if err != nil {
			return nil, meta, false, err
		}
		request.FeedURL = destination.u.String()
		feed, aliases, err = feedhandler.PrepareFoloRSS(ctx, s.store, user, request, destination.scope, retry)
		if err != nil {
			return nil, meta, false, err
		}
	}
	category := strings.TrimSpace(optional(input.Category))
	if category == "" {
		category = storage.FoloUncategorized
	}
	id, created, err := s.store.CreateFoloFeed(ctx, feed, meta, category, s.quota, aliases, item)
	if err != nil {
		return nil, meta, false, err
	}
	if !created {
		existing, stored, err := s.lookup(ctx, user, idOf(feedKind, id), "")
		return existing, stored, false, err
	}
	meta.FeedID = id
	return feed, meta, true, nil
}

func (s *server) discovery(ctx context.Context, user int64, address string) ([]obj, error) {
	if isLogical(address) {
		logical, err := rsshub.Logical(address)
		if err != nil {
			return nil, bad(422, err.Error())
		}
		attempts, _, err := s.rsshubAttempts(ctx, user, "")
		if err != nil {
			return nil, err
		}
		result, err := feedhandler.FetchRSSHub(ctx, logical, attempts)
		if err != nil {
			return nil, bad(502, err.Error())
		}
		feed := feedModel(result.Feed, storage.FoloSubscription{Logical: &logical, InheritPrimary: true})
		feed["id"] = ""
		for _, hub := range attempts {
			if hub.ID == result.ProviderID {
				feed["rsshubProviders"] = []obj{rsshubProvider(hub)}
				break
			}
		}
		return []obj{feed}, nil
	}
	destination, err := ordinaryFeedTarget(address)
	if err != nil {
		return nil, err
	}

	finder := subscription.NewSubscriptionFinder(fetcher.NewRequestBuilder().WithContext(ctx).WithTimeout(config.Opts.HTTPClientTimeout()).
		WithFoloScope(destination.scope).WithUserAgent("", config.Opts.HTTPClientUserAgent()))
	matches, upstream := finder.FindSubscriptions(destination.u.String(), "", "")
	out := make([]obj, 0, len(matches))
	for _, item := range matches {
		public := item.URL
		if len(matches) == 1 && item.URL == destination.u.String() {
			public = address
		}
		out = append(out, obj{"id": "", "type": "feed", "title": item.Title, "url": public, "siteUrl": nil, "description": nil, "image": nil})
	}
	if finder.IsFeedAlreadyDownloaded() {
		return out, nil
	}
	order, err := s.store.FoloHubOrder(ctx, user)
	if err != nil {
		return nil, err
	}
	page, _ := url.Parse(address)
	routes := []obj{}
	byURL := map[string]int{}
	for _, hub := range order {
		catalog, err := s.routeCatalogForHub(ctx, hub)
		if err != nil {
			continue
		}
		for _, match := range homepageRoutes(catalog, page) {
			key := match["url"].(string)
			if index, exists := byURL[key]; exists {
				routes[index]["rsshubProviders"] = append(routes[index]["rsshubProviders"].([]obj), rsshubProvider(hub))
			} else {
				match["rsshubProviders"] = []obj{rsshubProvider(hub)}
				byURL[key] = len(routes)
				routes = append(routes, match)
			}
		}
	}
	if upstream != nil && len(routes) == 0 {
		return nil, feedFailure(upstream)
	}
	return append(out, routes...), nil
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
		f, meta, created, err := s.subscribe(r.Context(), uid(r), change)
		if err != nil {
			return err
		}
		if !created {
			return bad(409, "Already subscribed to this feed")
		}
		counts, err := s.store.FetchCounters(uid(r))
		if err != nil {
			return err
		}
		return s.syncAck(w, r, obj{"feed": feedModel(f, meta), "list": nil, "unread": map[string]int{idOf(feedKind, f.ID): counts.UnreadCounters[f.ID]}})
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
			nativeIDs, err := feedIDs(ids)
			if err != nil {
				return err
			}
			var override *int64
			if change.ChangeInstance {
				s.lock.Lock()
				defer s.lock.Unlock()
				if change.InstanceID == "" {
					inherit := int64(-1)
					override = &inherit
				} else {
					_, binding, err := s.rsshubAttempts(r.Context(), uid(r), change.InstanceID)
					if err != nil {
						return err
					}
					override = binding
				}
			}
			if err := s.store.UpdateFoloFeeds(r.Context(), uid(r), nativeIDs, storage.FoloFeedProperties{
				Category: change.Category, Title: change.Title, View: change.View,
				Hidden: change.HideFromTimeline, Private: change.IsPrivate, HubOverride: override,
			}); err != nil {
				return managementError(err)
			}
			return s.syncAck(w, r, obj{})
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
		if len(ids) != 0 {
			nativeIDs, err := feedIDs(ids)
			if err != nil {
				return err
			}
			if err := s.store.DeleteFoloFeeds(r.Context(), uid(r), nativeIDs, false); err != nil {
				return err
			}
		}
		return s.syncAck(w, r, obj{})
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
			return s.preview(w, r, q.Get("url"), q.Get("instanceId"), limit)
		}
		if f == nil {
			return bad(404, "Feed not found")
		}
		entries, err := s.store.NewEntryQueryBuilder(uid(r)).WithFeedID(f.ID).WithEnclosures().
			WithSorting("published_at", "desc").WithLimit(limit).GetEntries()
		if err != nil {
			return err
		}
		preview := []obj{}
		for _, entry := range entries {
			preview = append(preview, entryModel(entry, false, mediaOrigin(r)))
		}
		return data(w, obj{"feed": feedModel(f, meta), "entries": preview, "subscription": subscriptionModel(f, meta), "readCount": f.ReadCount, "subscriptionCount": 1})
	})
	s.add("GET /categories", true, func(w http.ResponseWriter, r *http.Request) error {
		view, err := integer(r, "view", -1, -1, 5)
		if err != nil {
			return err
		}
		names := []string{}
		if view < 0 {
			categories, err := s.store.Categories(uid(r))
			if err != nil {
				return err
			}
			for _, category := range categories {
				if category.Title != storage.FoloUncategorized {
					names = append(names, category.Title)
				}
			}
		} else {
			feeds, err := s.store.Feeds(uid(r))
			if err != nil {
				return err
			}
			metadata, err := s.store.FoloSubscriptions(r.Context(), uid(r))
			if err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, feed := range feeds {
				if feed.Category != nil && metadata[feed.ID].View == view && feed.Category.Title != storage.FoloUncategorized && !seen[feed.Category.Title] {
					names = append(names, feed.Category.Title)
					seen[feed.Category.Title] = true
				}
			}
			slices.Sort(names)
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
		req.Keyword = strings.TrimSpace(req.Keyword)
		if _, err := rsshub.HTTPURL(req.Keyword); err == nil || isLogical(req.Keyword) {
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
func (s *server) preview(w http.ResponseWriter, r *http.Request, address, instance string, limit int) error {
	ctx, user := r.Context(), uid(r)
	var f *model.Feed
	var provider obj
	meta := storage.FoloSubscription{}
	if isLogical(address) {
		logical, err := rsshub.Logical(address)
		if err != nil {
			return bad(422, err.Error())
		}
		attempts, binding, err := s.rsshubAttempts(ctx, user, instance)
		if err != nil {
			return err
		}
		result, err := feedhandler.FetchRSSHub(ctx, logical, attempts)
		if err != nil {
			return bad(502, err.Error())
		}
		f = result.Feed
		meta.Logical, meta.InheritPrimary = &logical, binding == nil
		if binding != nil && *binding > 0 {
			meta.InstanceID = binding
		}
		for _, hub := range attempts {
			if hub.ID == result.ProviderID {
				provider = rsshubProvider(hub)
				break
			}
		}
	} else {
		if instance != "" {
			return bad(422, "An RSSHub URL is required to select an instance")
		}
		t, err := ordinaryFeedTarget(address)
		if err != nil {
			return err
		}
		response := fetcher.NewResponseHandler(fetcher.NewRequestBuilder().WithContext(ctx).WithFoloScope(t.scope).
			WithTimeout(config.Opts.HTTPClientTimeout()).WithUserAgent("", config.Opts.HTTPClientUserAgent()).ExecuteRequest(t.u.String()))
		defer response.Close()
		if failure := response.LocalizedError(); failure != nil {
			return feedFailure(failure)
		}
		body, failure := response.ReadBody(config.Opts.HTTPClientMaxBodySize())
		if failure != nil {
			return feedFailure(failure)
		}
		f, err = parser.ParseFeed(response.EffectiveURL(), bytes.NewReader(body))
		if err != nil {
			return bad(422, "This address is not a feed. Use Discover to find a feed on the website.")
		}
		f.FeedURL = t.u.String()
	}
	feed := feedModel(f, meta)
	if provider != nil {
		feed["rsshubProvider"] = provider
	}
	feed["id"] = ""
	entries := []obj{}
	for i, e := range f.Entries {
		if i >= limit {
			break
		}
		e.Feed = f
		e.Content = sanitizer.SanitizeHTML(e.URL, e.Content, &sanitizer.SanitizerOptions{})
		item := entryModel(e, true, mediaOrigin(r))
		item["id"] = idOf(entryKind, wireStep-1-int64(i))
		entries = append(entries, item)
	}
	return data(w, obj{"feed": feed, "entries": entries, "readCount": 0, "subscriptionCount": 0})
}
