// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"miniflux.app/v2/internal/storage"
)

type settingValidator func(json.RawMessage) bool

func settingBool(value json.RawMessage) bool {
	return bytes.Equal(value, []byte("true")) || bytes.Equal(value, []byte("false"))
}

func nullableSettingBool(value json.RawMessage) bool {
	return settingBool(value) || bytes.Equal(value, []byte("null"))
}

func settingString(limit int) settingValidator {
	return func(value json.RawMessage) bool {
		var result *string
		return json.Unmarshal(value, &result) == nil && result != nil && len(*result) <= limit
	}
}

func settingNumber(minimum, maximum float64) settingValidator {
	return func(value json.RawMessage) bool {
		result, err := strconv.ParseFloat(string(value), 64)
		return err == nil && result >= minimum && result <= maximum
	}
}

func settingEnum(values ...string) settingValidator {
	return func(value json.RawMessage) bool {
		var result string
		if json.Unmarshal(value, &result) != nil {
			return false
		}
		for _, valid := range values {
			if result == valid {
				return true
			}
		}
		return false
	}
}

func settingList(limit int, item settingValidator) settingValidator {
	return func(value json.RawMessage) bool {
		var list []json.RawMessage
		if json.Unmarshal(value, &list) != nil || list == nil || len(list) > limit {
			return false
		}
		for _, child := range list {
			if !item(child) {
				return false
			}
		}
		return true
	}
}

func settingObject(fields map[string]settingValidator) settingValidator {
	return func(value json.RawMessage) bool {
		var result map[string]json.RawMessage
		if json.Unmarshal(value, &result) != nil || len(result) != len(fields) {
			return false
		}
		for key, validate := range fields {
			if !validate(result[key]) {
				return false
			}
		}
		return true
	}
}

func settingToolbarItem(value json.RawMessage) bool {
	return settingString(80)(value) || settingNumber(0, 10000)(value)
}

var settingTabs = map[string]map[string]settingValidator{
	"general": {
		"unreadOnly":                         settingBool,
		"timelineSortOrder":                  settingEnum("asc", "desc"),
		"scrollMarkUnread":                   settingBool,
		"hoverMarkUnread":                    settingBool,
		"renderMarkUnread":                   settingBool,
		"groupByDate":                        settingBool,
		"jumpOutLinkWarn":                    settingBool,
		"dimRead":                            settingBool,
		"autoGroup":                          settingBool,
		"hideAllReadSubscriptions":           settingBool,
		"hidePrivateSubscriptionsInTimeline": settingBool,
		"showQuickTimeline":                  settingBool,
		"autoExpandLongSocialMedia":          settingBool,
		"autoPlayVideo":                      settingBool,
		"enhancedSettings":                   settingBool,
		"openLinksInExternalApp":             settingBool,
	},
	"appearance": {
		"entryColWidth":           settingNumber(0, 20000),
		"feedColWidth":            settingNumber(0, 20000),
		"sidebarShowUnreadCount":  settingBool,
		"hideExtraBadge":          settingBool,
		"thumbnailRatio":          settingEnum("square", "original"),
		"uiTextSize":              settingNumber(0, 300),
		"showDockBadge":           settingBool,
		"modalOverlay":            settingBool,
		"modalDraggable":          settingBool,
		"reduceMotion":            settingBool,
		"usePointerCursor":        nullableSettingBool,
		"readerRenderInlineStyle": settingBool,
		"codeHighlightThemeLight": settingString(80),
		"codeHighlightThemeDark":  settingString(80),
		"guessCodeLanguage":       settingBool,
		"hideRecentReader":        settingBool,
		"pictureViewMasonry":      settingBool,
		"pictureViewImageOnly":    settingBool,
		"wideMode":                settingBool,
		"contentFontSize":         settingNumber(0, 300),
		"dateFormat":              settingString(80),
		"contentLineHeight":       settingNumber(0, 300),
		"showUnreadCountViewAndSubscriptionMobile": settingBool,
		"showUnreadCountBadgeMobile":               settingBool,
		"discoverLanguage":                         settingEnum("all", "eng", "cmn", "fra"),
		"toolbarOrder": settingObject(map[string]settingValidator{
			"main": settingList(70, settingToolbarItem),
			"more": settingList(70, settingToolbarItem),
		}),
		"timelineTabs": settingObject(map[string]settingValidator{
			"visible": settingList(12, settingString(40)),
			"hidden":  settingList(12, settingString(40)),
		}),
		"spotlights": settingList(100, settingObject(map[string]settingValidator{
			"id":            settingString(100),
			"enabled":       settingBool,
			"pattern":       settingString(300),
			"patternType":   settingEnum("keyword", "regex"),
			"caseSensitive": settingBool,
			"color":         settingString(32),
		})),
		"spotlightsUpdated": settingNumber(0, maxSyncID),
	},
}

func (s *server) getSettings(w http.ResponseWriter, r *http.Request) error {
	rows, err := s.store.FoloSettings(r.Context(), uid(r))
	if err != nil {
		return err
	}
	settings, updated, versions := obj{}, obj{}, obj{}
	selection := r.URL.Query().Get("tab")
	tabs := strings.Split(selection, ",")
	for _, row := range rows {
		if selection != "" && !slices.Contains(tabs, row.Tab) {
			continue
		}
		settings[row.Tab] = row.Payload
		updated[row.Tab] = iso(row.UpdatedAt)
		versions[row.Tab] = row.Version
	}
	return wire(w, obj{"code": 0, "settings": settings, "updated": updated, "versions": versions})
}

func safeSettingPatch(tab string, request map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	allowed, ok := settingTabs[tab]
	if !ok {
		return nil, bad(404, "Settings tab unavailable")
	}
	result := make(map[string]json.RawMessage)
	for key, value := range request {
		validate := allowed[key]
		if validate == nil {
			continue
		}
		if !validate(value) {
			return nil, bad(422, "Invalid setting "+key)
		}
		result[key] = value
	}
	return result, nil
}

func (s *server) patchSettings(w http.ResponseWriter, r *http.Request) error {
	tab := r.PathValue("tab")
	var request map[string]json.RawMessage
	if err := decode(w, r, &request); err != nil {
		return err
	}
	if request == nil {
		return bad(422, "Invalid settings request")
	}
	var expected *int64
	if value, ok := request["expectedVersion"]; ok {
		version, err := strconv.ParseInt(string(value), 10, 64)
		if err != nil || version < 0 || version > maxSyncID {
			return bad(422, "Invalid expectedVersion")
		}
		expected = &version
	}
	patch, err := safeSettingPatch(tab, request)
	if err != nil {
		return err
	}
	var raw []byte
	if len(patch) != 0 {
		raw, err = json.Marshal(patch)
		if err != nil {
			return err
		}
	}
	version, err := s.store.PutFoloSettings(r.Context(), uid(r), tab, raw, expected)
	if errors.Is(err, storage.ErrFoloSettingsVersion) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		return wire(w, obj{"code": http.StatusConflict, "message": "Settings changed since they were loaded", "version": version})
	}
	if err != nil {
		return err
	}
	return s.syncAck(w, r, obj{"version": version})
}
