// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"

	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
)

type outline struct {
	Text     string    `xml:"text,attr,omitempty"`
	Title    string    `xml:"title,attr,omitempty"`
	URL      string    `xml:"xmlUrl,attr,omitempty"`
	Type     string    `xml:"type,attr,omitempty"`
	View     *int      `xml:"foloView,attr,omitempty"`
	Category *string   `xml:"foloCategory,attr,omitempty"`
	Private  *bool     `xml:"foloPrivate,attr,omitempty"`
	Hidden   *bool     `xml:"foloHidden,attr,omitempty"`
	Children []outline `xml:"outline"`
}
type opmlDocument struct {
	XMLName   xml.Name  `xml:"opml"`
	Version   string    `xml:"version,attr"`
	HeadTitle string    `xml:"head>title"`
	Outlines  []outline `xml:"body>outline"`
}
type opmlItem struct {
	URL      string  `json:"url"`
	Title    *string `json:"title"`
	Category *string `json:"category"`
	View     int     `json:"view"`
	UserID   string  `json:"userId"`
	Private  *bool   `json:"isPrivate,omitempty"`
	Hidden   *bool   `json:"hideFromTimeline,omitempty"`
}

func opmlURL(value string) string {
	value = strings.TrimSpace(value)
	if isLogical(value) {
		logical, _ := rsshub.Logical(value)
		return logical
	}
	u, err := url.Parse(value)
	if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.User = nil
	query := u.Query()
	for key := range query {
		switch strings.ToLower(key) {
		case "key", "token", "code", "access_token", "api_key", "apikey", "password", "auth":
			delete(query, key)
		}
	}
	u.RawQuery = query.Encode()
	return u.String()
}

func readOPML(reader *xml.Decoder, user string) ([]opmlItem, error) {
	var doc opmlDocument
	if err := reader.Decode(&doc); err != nil {
		return nil, bad(422, "Invalid OPML document")
	}
	flat := []opmlItem{}
	count := 0
	seen := map[string]bool{}
	var visit func([]outline, *string) error
	visit = func(nodes []outline, group *string) error {
		for _, item := range nodes {
			count++
			if count > 500 {
				return bad(422, "OPML exceeds 500 outlines")
			}
			var title *string
			if item.Title != "" {
				title = &item.Title
			} else if item.Text != "" {
				title = &item.Text
			}
			url := opmlURL(item.URL)
			if url != "" && !seen[url] {
				category := group
				if item.Category != nil {
					category = item.Category
				}
				view := 0
				if item.View != nil {
					view = *item.View
				}
				if view < 0 || view > 5 {
					return bad(422, "Invalid Folo view in OPML")
				}
				flat = append(flat, opmlItem{URL: url, Title: title, Category: category, View: view, UserID: user,
					Private: item.Private, Hidden: item.Hidden})
				seen[url] = true
			}
			next := group
			if title != nil {
				next = title
			}
			if err := visit(item.Children, next); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(doc.Outlines, nil); err != nil {
		return nil, err
	}
	return flat, nil
}
func (s *server) registerOPML() {
	s.add("POST /subscriptions/parse-opml", true, func(w http.ResponseWriter, r *http.Request) error {
		body := http.MaxBytesReader(w, r.Body, 1<<20)
		entries, err := readOPML(xml.NewDecoder(body), idOf(userKind, uid(r)))
		if err != nil {
			return err
		}
		feeds, err := s.store.Feeds(uid(r))
		if err != nil {
			return err
		}
		return data(w, obj{"subscriptions": entries, "remaining": max(0, s.quota-len(feeds))})
	})
	s.add("POST /subscriptions/import", true, func(w http.ResponseWriter, r *http.Request) error {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return bad(422, "Expected an OPML upload of at most 1 MiB")
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("file")
		if err != nil {
			return bad(422, "OPML file required")
		}
		defer file.Close()
		entries, err := readOPML(xml.NewDecoder(file), idOf(userKind, uid(r)))
		if err != nil {
			return err
		}
		var selected map[string]bool
		if raw := r.FormValue("items"); raw != "" {
			var items []string
			if json.Unmarshal([]byte(raw), &items) != nil || len(items) > 500 {
				return bad(422, "Invalid OPML selection")
			}
			selected = map[string]bool{}
			for _, url := range items {
				selected[url] = true
			}
		}
		added, conflicts, failed := []obj{}, []obj{}, []obj{}
		for _, item := range entries {
			if selected != nil && !selected[item.URL] {
				continue
			}
			feed, _, created, err := s.subscribe(r.Context(), uid(r), feedChange{URL: item.URL, Title: item.Title, Category: item.Category, View: &item.View, IsPrivate: item.Private, HideFromTimeline: item.Hidden})
			if err != nil {
				failed = append(failed, obj{"url": item.URL, "title": item.Title})
				continue
			}
			result := obj{"id": idOf(feedKind, feed.ID), "url": item.URL, "title": feed.Title}
			if created {
				added = append(added, result)
			} else {
				conflicts = append(conflicts, result)
			}
		}
		head, err := s.store.FoloSyncHead(r.Context(), uid(r))
		if err != nil {
			return err
		}
		return wire(w, obj{"code": 0, "lastSyncId": head, "data": obj{"successfulItems": added, "conflictItems": conflicts, "parsedErrorItems": failed}})
	})
	s.add("GET /subscriptions/export", true, func(w http.ResponseWriter, r *http.Request) error {
		feeds, err := s.store.Feeds(uid(r))
		if err != nil {
			return err
		}
		maps, err := s.store.FoloSubscriptions(r.Context(), uid(r))
		if err != nil {
			return err
		}
		doc := opmlDocument{Version: "2.0", HeadTitle: "FoloScale"}
		groups := map[string]int{}
		names := []string{"Articles", "Social", "Pictures", "Videos", "Audios", "Notifications"}
		for _, feed := range feeds {
			meta := maps[feed.ID]
			item := outline{Text: feed.Title, Title: feed.Title, Type: "rss", URL: opmlURL(feed.FeedURL)}
			if meta.Logical != nil {
				item.URL = opmlURL(*meta.Logical)
			}
			if item.URL == "" {
				continue
			}
			view, private, hidden := meta.View, meta.FeedID == 0 || meta.Private, feed.HideGlobally
			item.View, item.Private, item.Hidden = &view, &private, &hidden
			category := ""
			if feed.Category != nil && feed.Category.Title != storage.FoloUncategorized {
				category = feed.Category.Title
			}
			item.Category = &category
			if meta.Label != nil {
				item.Title, item.Text = *meta.Label, *meta.Label
			}
			group := names[max(0, min(5, meta.View))]
			if r.URL.Query().Get("folderMode") == "category" && feed.Category != nil {
				group = feed.Category.Title
			}
			index, ok := groups[group]
			if !ok {
				index = len(doc.Outlines)
				groups[group] = index
				doc.Outlines = append(doc.Outlines, outline{Text: group, Title: group})
			}
			doc.Outlines[index].Children = append(doc.Outlines[index].Children, item)
		}
		bytes, err := xml.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="folo.opml"`)
		_, err = w.Write(append([]byte(xml.Header), bytes...))
		return err
	})
}
