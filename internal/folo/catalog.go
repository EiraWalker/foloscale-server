// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
)

const maxCatalogBytes = 24 << 20

type catalogSnapshot struct {
	routes  catalog
	expires time.Time
}

func (s *server) chooseHub(ctx context.Context, user int64, id string) (*storage.FoloHub, error) {
	if id == "" {
		order, err := s.store.FoloHubOrder(ctx, user)
		if err != nil || len(order) == 0 {
			return nil, err
		}
		return &order[0], nil
	}
	if id == "server" {
		order, err := s.store.FoloHubOrder(ctx, user)
		if err != nil {
			return nil, err
		}
		for _, hub := range order {
			if hub.ID == 0 {
				return &hub, nil
			}
		}
		return nil, bad(404, "The server RSSHub instance is unavailable")
	}
	return s.hub(ctx, user, id)
}

func (s *server) routeCatalog(ctx context.Context, user int64, id string) (catalog, error) {
	hub, err := s.chooseHub(ctx, user, id)
	if err != nil {
		return nil, err
	}
	if hub == nil {
		return nil, bad(422, "Configure an RSSHub instance to load its route directory")
	}
	return s.routeCatalogForHub(ctx, *hub)
}

func (s *server) routeCatalogForHub(ctx context.Context, hub storage.FoloHub) (catalog, error) {
	file := os.Getenv("FOLO_RSSHUB_ROUTES_FILE")
	key := hubID(hub) + ":" + hub.Base

	s.catalogMu.Lock()
	snapshot := s.catalogs[key]
	s.catalogMu.Unlock()
	if time.Now().Before(snapshot.expires) {
		if len(snapshot.routes) == 0 {
			return nil, bad(502, "The RSSHub route directory is unavailable")
		}
		return snapshot.routes, nil
	}
	var raw []byte
	target, targetErr := resolveHub("rsshub://api/namespace", &hub)
	if targetErr != nil {
		return nil, targetErr
	}
	response := fetcher.NewResponseHandler(fetcher.NewRequestBuilder().WithContext(ctx).WithFoloScope(target.scope).
		WithTimeout(config.Opts.HTTPClientTimeout()).ExecuteRequest(target.u.String()))
	defer response.Close()
	if response.LocalizedError() == nil {
		if body, failure := response.ReadBody(maxCatalogBytes); failure == nil {
			raw = body
		}
	}

	routes, err := parseCatalog(raw)
	// An administrator may supply metadata for the server-managed instance.
	if (err != nil || len(routes) == 0) && file != "" && hub.ID == 0 {
		if info, statErr := os.Stat(file); statErr == nil && info.Size() <= maxCatalogBytes {
			if content, readErr := os.ReadFile(file); readErr == nil {
				routes, err = parseCatalog(content)
			}
		}
	}
	ttl := 15 * time.Minute
	if err != nil || len(routes) == 0 {
		routes, ttl = snapshot.routes, time.Minute
	}
	s.catalogMu.Lock()
	if len(s.catalogs) >= 12 {
		clear(s.catalogs)
	}
	s.catalogs[key] = catalogSnapshot{routes, time.Now().Add(ttl)}
	s.catalogMu.Unlock()
	if len(routes) == 0 {
		return nil, bad(502, "The RSSHub route directory is unavailable")
	}
	return routes, nil
}

var radarToken = regexp.MustCompile(`:(\w+)(\{[^}]+\})?([+*?])?|\*(\w*)`)
var radarQuery = regexp.MustCompile(`\?[^/?#]*=`)

func radarPath(pattern, value string, parameters map[string]string) bool {
	var expression strings.Builder
	expression.WriteString("(?i)^")
	var names []string
	for _, segment := range strings.Split(strings.Trim(pattern, "/"), "/") {
		if segment == "" {
			continue
		}
		matches := radarToken.FindAllStringSubmatchIndex(segment, -1)
		optional := len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(segment) && strings.HasSuffix(segment, "?")
		if optional {
			expression.WriteString("(?:")
		}
		expression.WriteByte('/')
		end := 0
		for _, match := range matches {
			expression.WriteString(regexp.QuoteMeta(segment[end:match[0]]))
			part := func(index int) string {
				if match[index] < 0 {
					return ""
				}
				return segment[match[index]:match[index+1]]
			}
			name, rule := part(2), "[^/]+"
			switch {
			case name == "":
				name, rule = part(8), ".*"
			case part(4) != "":
				rule = strings.Trim(part(4), "{}")
			case part(6) == "*":
				rule = ".*"
			case part(6) == "+":
				rule = ".+"
			}
			names = append(names, name)
			expression.WriteString("(?P<radar" + strconv.Itoa(len(names)-1) + ">" + rule + ")")
			end = match[1]
		}
		expression.WriteString(regexp.QuoteMeta(segment[end:]))
		if optional {
			expression.WriteString(")?")
		}
	}
	expression.WriteString("/?$")
	compiled, err := regexp.Compile(expression.String())
	if err != nil {
		return false
	}
	matched := compiled.FindStringSubmatch(value)
	if matched == nil {
		return false
	}
	for i, name := range names {
		if index := compiled.SubexpIndex("radar" + strconv.Itoa(i)); index > 0 && matched[index] != "" {
			parameters[name] = matched[index]
		}
	}
	return true
}

func radarSource(source string, address *url.URL) (map[string]string, bool) {
	host, path, _ := strings.Cut(source, "/")
	if !strings.EqualFold(strings.TrimPrefix(strings.ToLower(host), "www."), strings.TrimPrefix(strings.ToLower(address.Hostname()), "www.")) {
		return nil, false
	}
	path, fragment, hasFragment := strings.Cut(path, "#")
	params := map[string]string{}
	if hasFragment && !radarPath(fragment, "/"+strings.TrimLeft(address.EscapedFragment(), "/"), params) {
		return nil, false
	}
	if index := radarQuery.FindStringIndex(path); index != nil {
		query, err := url.ParseQuery(path[index[0]+1:])
		if err != nil {
			return nil, false
		}
		path = path[:index[0]]
		for name, values := range query {
			actual := address.Query().Get(name)
			expected := values[0]
			if actual == "" {
				if strings.HasPrefix(expected, ":") && strings.HasSuffix(expected, "?") {
					continue
				}
				return nil, false
			}
			if strings.HasPrefix(expected, ":") {
				params[strings.TrimSuffix(expected[1:], "?")] = url.PathEscape(actual)
			} else if expected != "*" && expected != actual {
				return nil, false
			}
		}
	}
	return params, radarPath(path, address.EscapedPath(), params)
}

func homepageRoutes(routes catalog, address *url.URL) []obj {
	type match struct{ title, path string }
	var matches []match
	seen := map[string]bool{}
	for prefix, ns := range routes {
		for path, item := range ns.Routes {
			for _, rule := range item.Radar {
				for _, source := range rule.Source {
					values, matched := radarSource(source, address)
					if !matched {
						continue
					}
					target := path
					if rule.Target != "" {
						target = "/" + prefix + "/" + strings.TrimLeft(rule.Target, "/")
					}
					missing := false
					target = radarToken.ReplaceAllStringFunc(target, func(token string) string {
						parts := radarToken.FindStringSubmatch(token)
						name := parts[1]
						if name == "" {
							name = parts[4]
						}
						value, ok := values[name]
						missing = missing || (!ok && parts[3] != "?")
						return value
					})
					out, err := rsshub.Logical(rsshub.Prefix + strings.Trim(strings.ReplaceAll(target, "//", "/"), "/"))
					if !missing && err == nil && !seen[out] {
						seen[out] = true
						title := rule.Title
						if title == "" {
							title = item.Name
						}
						matches = append(matches, match{title, out})
					}
				}
			}
		}
	}
	slices.SortFunc(matches, func(a, b match) int { return strings.Compare(a.path, b.path) })
	out := make([]obj, 0, len(matches))
	for _, item := range matches {
		out = append(out, obj{"id": "", "type": "feed", "title": item.title, "url": item.path, "siteUrl": address.String()})
	}
	return out
}
