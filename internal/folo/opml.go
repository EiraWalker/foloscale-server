// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"strings"
)

type outline struct {
	Text     string    `xml:"text,attr,omitempty"`
	Title    string    `xml:"title,attr,omitempty"`
	URL      string    `xml:"xmlUrl,attr,omitempty"`
	Type     string    `xml:"type,attr,omitempty"`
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
			url := strings.TrimSpace(item.URL)
			if url != "" && !seen[url] {
				flat = append(flat, opmlItem{URL: url, Title: title, Category: group, UserID: user})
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
			feed, _, created, err := s.subscribe(r.Context(), uid(r), feedChange{URL: item.URL, Title: item.Title, Category: item.Category})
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
		return data(w, obj{"successfulItems": added, "conflictItems": conflicts, "parsedErrorItems": failed})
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
			item := outline{Text: feed.Title, Title: feed.Title, Type: "rss", URL: feed.FeedURL}
			if meta.Logical != nil {
				item.URL = *meta.Logical
			}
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
