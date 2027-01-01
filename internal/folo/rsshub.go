// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
)

type radarRule struct {
	Title  string   `json:"title"`
	Source []string `json:"source"`
	Target string   `json:"target"`
}

type route struct {
	Path        string            `json:"path"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Location    string            `json:"location"`
	Example     string            `json:"example"`
	Categories  []string          `json:"categories"`
	Maintainers []string          `json:"maintainers"`
	Parameters  map[string]string `json:"parameters"`
	View        *int              `json:"view,omitempty"`
	Radar       []radarRule       `json:"radar,omitempty"`
}
type namespace struct {
	Name        string           `json:"name"`
	URL         string           `json:"url"`
	Description string           `json:"description"`
	Lang        string           `json:"lang"`
	Routes      map[string]route `json:"routes"`
}
type catalog map[string]namespace
type rawRoute struct {
	Path                                 json.RawMessage
	Parameters                           map[string]json.RawMessage
	Name, Description, Location, Example string
	Categories, Maintainers              []string
	View                                 *int
	Radar                                []struct {
		Title  string
		Source []string
		Target json.RawMessage
	}
}

func parseCatalog(bytes []byte) (catalog, error) {
	raw := map[string]struct {
		Name, URL, Description, Lang string
		Routes                       map[string]rawRoute
	}{}
	if err := json.Unmarshal(bytes, &raw); err != nil {
		return nil, err
	}
	out := catalog{}
	for key, value := range raw {
		n := namespace{Name: value.Name, URL: value.URL, Description: value.Description, Lang: value.Lang, Routes: map[string]route{}}
		prefix := "/" + key
		for name, item := range value.Routes {
			paths := []string{name}
			var pathsValue []string
			var pathValue string
			if json.Unmarshal(item.Path, &pathsValue) == nil && len(pathsValue) > 0 {
				paths = pathsValue
			} else if json.Unmarshal(item.Path, &pathValue) == nil && pathValue != "" {
				paths = []string{pathValue}
			}
			args := map[string]string{}
			for key, arg := range item.Parameters {
				var desc string
				if json.Unmarshal(arg, &desc) != nil {
					var details struct{ Description string }
					if json.Unmarshal(arg, &details) == nil {
						desc = details.Description
					}
				}
				args[key] = desc
			}
			for _, path := range paths {
				local := "/" + strings.TrimLeft(path, "/")
				if local == prefix || strings.HasPrefix(local, prefix+"/") {
					local = strings.TrimPrefix(local, prefix)
				}
				if local == "" {
					local = "/"
				}
				rules := []radarRule{}
				for _, rule := range item.Radar {
					var target string
					_ = json.Unmarshal(rule.Target, &target)
					rules = append(rules, radarRule{Title: rule.Title, Source: rule.Source, Target: target})
				}
				n.Routes[prefix+local] = route{Path: local, Name: item.Name, Description: item.Description, Location: item.Location, Example: item.Example,
					Categories: append([]string{}, item.Categories...), Maintainers: append([]string{}, item.Maintainers...), Parameters: args, View: item.View, Radar: rules}
			}
		}
		out[key] = n
	}
	return out, nil
}
func wireHub(h storage.FoloHub) obj {
	id := hubID(h)
	return obj{"id": id, "ownerUserId": idOf(userKind, h.UserID), "price": 0, "userLimit": nil, "description": nil,
		"errorMessage": nil, "errorAt": nil, "userCount": 1, "owner": nil, "baseUrl": h.Base, "hasAccessKey": h.Key != "", "managed": h.ID == 0}
}
func (s *server) hub(ctx context.Context, user int64, wireID string) (*storage.FoloHub, error) {
	id, err := readID(hubKind, wireID)
	if err != nil {
		return nil, err
	}
	hub, err := s.store.FoloHub(ctx, user, id)
	if err != nil {
		return nil, err
	}
	if hub == nil {
		return nil, bad(404, "RSSHub instance not found")
	}
	return hub, nil
}
func hubID(hub storage.FoloHub) string {
	if hub.ID == 0 {
		return "server"
	}
	return idOf(hubKind, hub.ID)
}

func (s *server) registerRSSHub() {
	s.add("POST /rsshub", true, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			ID, BaseURL string
			AccessKey   *string
		}
		if err := decode(w, r, &req); err != nil {
			return err
		}
		if len(optional(req.AccessKey)) > 512 {
			return bad(422, "RSSHub access key is too long")
		}
		base, err := rsshub.Base(req.BaseURL)
		if err != nil {
			return bad(422, err.Error())
		}
		user := uid(r)
		s.lock.Lock()
		defer s.lock.Unlock()
		var hub *storage.FoloHub
		if req.ID != "" {
			hub, err = s.hub(r.Context(), user, req.ID)
			if err != nil {
				return err
			}
		}
		key := optional(req.AccessKey)
		if hub != nil && req.AccessKey == nil && hub.Base == base.String() {
			key = hub.Key
		}
		if err := checkHub(base.String(), key); err != nil {
			return err
		}
		if hub == nil {
			err = s.store.CreateFoloHub(r.Context(), user, base.String(), key)
			if errorKind(err) == "23505" {
				return bad(409, "RSSHub instance already exists")
			}
		} else {
			s.catalogMu.Lock()
			delete(s.catalogs, hubID(*hub)+":"+hub.Base)
			s.catalogMu.Unlock()
			hub.Base, hub.Key = base.String(), key
			err = s.store.UpdateFoloHub(r.Context(), user, *hub)
		}
		if err != nil {
			return err
		}
		return success(w)
	})
	s.add("GET /rsshub/list", true, func(w http.ResponseWriter, r *http.Request) error {
		hubs, err := s.store.FoloHubOrder(r.Context(), uid(r))
		if err != nil {
			return err
		}
		out := []obj{}

		for _, hub := range hubs {
			out = append(out, wireHub(hub))
		}
		return data(w, out)
	})
	s.add("GET /rsshub", true, func(w http.ResponseWriter, r *http.Request) error {
		hub, err := s.chooseHub(r.Context(), uid(r), r.URL.Query().Get("id"))
		if err != nil {
			return err
		}
		if hub == nil {
			return bad(404, "RSSHub instance not found")
		}
		instance := wireHub(*hub)
		if !hub.Created.IsZero() {
			instance["createdAt"] = iso(hub.Created)
		}
		return data(w, obj{"instance": instance, "purchase": nil})
	})
	s.add("GET /rsshub/check", true, func(w http.ResponseWriter, r *http.Request) error {
		hub, err := s.chooseHub(r.Context(), uid(r), r.URL.Query().Get("id"))
		if err != nil {
			return err
		}
		if hub == nil {
			return bad(404, "RSSHub instance not found")
		}
		if err := checkHub(hub.Base, hub.Key); err != nil {
			return err
		}
		return data(w, obj{"reachable": true})
	})
	s.add("POST /rsshub/use", true, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			ID          *string
			FallbackIDs []string
		}
		if err := decode(w, r, &req); err != nil {
			return err
		}
		user := uid(r)
		s.lock.Lock()
		defer s.lock.Unlock()
		order, err := s.store.FoloHubOrder(r.Context(), user)
		if err != nil {
			return err
		}
		available := make(map[string]int64, len(order))
		for _, hub := range order {
			available[hubID(hub)] = hub.ID
		}
		primary := int64(0)
		if req.ID != nil {
			var ok bool
			primary, ok = available[*req.ID]
			if !ok {
				return bad(404, "RSSHub instance not found")
			}
		} else if _, hasManaged := available["server"]; !hasManaged && len(order) > 0 {
			primary = order[0].ID
		}
		remaining := make([]int64, 0, len(order))
		seen := map[int64]bool{primary: true}
		for _, id := range req.FallbackIDs {
			value, ok := available[id]
			if !ok || seen[value] {
				return bad(422, "Invalid RSSHub fallback order")
			}
			seen[value] = true
			remaining = append(remaining, value)
		}
		for _, hub := range order {
			if !seen[hub.ID] {
				remaining = append(remaining, hub.ID)
			}
		}
		if err = s.store.SetFoloHubOrder(r.Context(), user, primary, remaining); err != nil {
			return err
		}
		return success(w)
	})
	s.add("GET /rsshub/status", true, func(w http.ResponseWriter, r *http.Request) error {
		order, err := s.store.FoloHubOrder(r.Context(), uid(r))
		if err != nil {
			return err
		}
		fallbacks := []string{}
		out := obj{"purchase": nil, "configured": len(order) > 0}
		if len(order) > 0 {
			primary := order[0]
			out["defaultBaseUrl"] = primary.Base
			out["usage"] = obj{"id": hubID(primary), "rsshubId": hubID(primary), "userId": idOf(userKind, uid(r))}
			for _, hub := range order[1:] {
				fallbacks = append(fallbacks, hubID(hub))
			}
		}
		out["fallbackIds"] = fallbacks
		return data(w, out)
	})

	s.add("DELETE /rsshub", true, func(w http.ResponseWriter, r *http.Request) error {
		var req struct{ ID string }
		if err := decode(w, r, &req); err != nil {
			return err
		}
		s.lock.Lock()
		defer s.lock.Unlock()
		hub, err := s.hub(r.Context(), uid(r), req.ID)
		if err != nil {
			return err
		}
		order, err := s.store.FoloHubOrder(r.Context(), uid(r))
		if err != nil {
			return err
		}
		if len(order) > 0 && order[0].ID == hub.ID {
			if len(order) > 1 {
				return bad(409, "Choose a different primary RSSHub instance before deleting this one")
			}
			subscriptions, err := s.store.FoloSubscriptions(r.Context(), uid(r))
			if err != nil {
				return err
			}
			for _, sub := range subscriptions {
				if sub.Logical != nil && sub.InheritPrimary {
					return bad(409, "Configure another RSSHub instance for subscriptions that inherit the primary")
				}
			}
		}
		err = s.store.DeleteFoloHub(r.Context(), uid(r), hub.ID)
		if errorKind(err) == "23503" {
			return bad(409, "Change the provider on subscriptions using this instance before deleting it")
		}
		if err != nil {
			return err
		}
		return success(w)
	})
	s.add("GET /discover/rsshub", true, func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		wanted := q.Get("categories")
		if wanted == "" {
			wanted = q.Get("category")
		}
		routes, err := s.routeCatalog(r.Context(), uid(r), q.Get("instanceId"))
		if err != nil {
			return err
		}
		output := catalog{}
		for prefix, item := range routes {
			if ns := q.Get("namespace"); ns != "" && ns != prefix {
				continue
			}
			if lang := q.Get("lang"); lang != "" && lang != "all" && item.Lang != "" && item.Lang != lang {
				continue
			}
			filtered := map[string]route{}
			for path, r := range item.Routes {
				match := wanted == ""
				for _, category := range r.Categories {
					for name := range strings.SplitSeq(wanted, ",") {
						match = match || name == category
					}
				}
				search := strings.ToLower(strings.TrimSpace(q.Get("keyword")))
				if match && (search == "" || strings.Contains(strings.ToLower(path+" "+r.Name+" "+item.Name+" "+r.Description), search)) {
					filtered[path] = r
				}
			}
			if len(filtered) > 0 {
				item.Routes = filtered
				output[prefix] = item
			}
		}
		return data(w, output)
	})
	s.add("GET /discover/rsshub/route", true, func(w http.ResponseWriter, r *http.Request) error {
		key := "/" + strings.TrimLeft(strings.TrimPrefix(r.URL.Query().Get("route"), rsshub.Prefix), "/")
		prefix, _, _ := strings.Cut(strings.TrimPrefix(key, "/"), "/")
		routes, err := s.routeCatalog(r.Context(), uid(r), r.URL.Query().Get("instanceId"))
		if err != nil {
			return err
		}
		n := routes[prefix]
		item, exists := n.Routes[key]
		if !exists {
			return bad(404, "RSSHub route not found in the local catalog")
		}
		host := strings.TrimPrefix(strings.TrimPrefix(n.URL, "https://"), "http://")
		return data(w, obj{"route": item, "prefix": prefix, "name": n.Name, "description": n.Description, "url": host})
	})
	s.add("GET /discover/rsshub-analytics", true, s.analytics)
}
func matchRoute(expression, path string) bool {
	expected, actual := strings.Split(expression, "/"), strings.Split(path, "/")
	if len(actual) > len(expected) {
		return false
	}
	for i, piece := range expected {
		if i >= len(actual) {
			if !strings.HasPrefix(piece, ":") || !strings.HasSuffix(piece, "?") {
				return false
			}
		} else if !strings.HasPrefix(piece, ":") && actual[i] != piece {
			return false
		}
	}
	return true
}
func (s *server) analytics(w http.ResponseWriter, r *http.Request) error {
	routes, err := s.routeCatalog(r.Context(), uid(r), "")
	if err != nil {
		return err
	}
	maps, err := s.store.FoloSubscriptions(r.Context(), uid(r))
	if err != nil {
		return err
	}
	feeds, err := s.store.Feeds(uid(r))
	if err != nil {
		return err
	}
	type stats struct {
		Count int   `json:"subscriptionCount"`
		Top   []obj `json:"topFeeds"`
	}
	counts := map[string]*stats{}
	for _, feed := range feeds {
		meta := maps[feed.ID]
		if meta.Logical == nil {
			continue
		}
		path, _, _ := strings.Cut(strings.TrimPrefix(*meta.Logical, rsshub.Prefix), "?")
		prefix, _, _ := strings.Cut(path, "/")
		for key := range routes[prefix].Routes {
			if !matchRoute(key, "/"+path) {
				continue
			}
			if counts[key] == nil {
				counts[key] = &stats{Top: []obj{}}
			}
			record := counts[key]
			record.Count++
			if len(record.Top) < 5 {
				record.Top = append(record.Top, feedModel(feed, meta))
			}
		}
	}
	return data(w, counts)
}

func checkHub(address, key string) error {
	base, err := rsshub.Base(address)
	if err != nil {
		return bad(422, "Invalid RSSHub base URL")
	}
	scope, err := rsshub.InstanceScope(base, key)
	if err != nil {
		return bad(422, err.Error())
	}
	catalogURL, err := rsshub.Resolve("rsshub://api/namespace", base)
	if err != nil {
		return bad(422, "Invalid RSSHub base URL")
	}
	builder := fetcher.NewRequestBuilder().WithTimeout(config.Opts.HTTPClientTimeout()).WithFoloScope(scope)
	response, err := builder.ExecuteRequest(catalogURL.String())
	if err != nil {
		return bad(502, "Could not reach the RSSHub instance")
	}
	if response.StatusCode == http.StatusNotFound {
		response.Body.Close()
		response, err = builder.ExecuteRequest(base.String())
		if err != nil {
			return bad(502, "Could not reach the RSSHub instance")
		}
	}
	defer response.Body.Close()
	if response.StatusCode == 401 || response.StatusCode == 403 {
		return bad(422, "The RSSHub instance rejected the configured access key")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return bad(502, "The RSSHub instance health check failed")
	}
	return nil
}
