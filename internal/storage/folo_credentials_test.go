// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestProtectHubCredential(t *testing.T) {
	t.Setenv("FOLO_RSSHUB_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{21}, 32)))
	base := "https://rsshub.example.org/"
	stored, err := protectHubCredential(12, base, "fixture-only")
	if err != nil || strings.Contains(stored, "fixture-only") {
		t.Fatalf("credential protection failed: %v", err)
	}
	plaintext, err := restoreHubCredential(12, base, stored)
	if err != nil || plaintext != "fixture-only" {
		t.Fatalf("credential round-trip failed: %v", err)
	}
	if _, err := restoreHubCredential(13, base, stored); err == nil {
		t.Fatal("credential moved to a different user")
	}
	if _, err := restoreHubCredential(12, "https://other.example.org/", stored); err == nil {
		t.Fatal("credential moved to a different instance origin")
	}
	t.Setenv("FOLO_RSSHUB_ENCRYPTION_KEY", "")
	if _, err := restoreHubCredential(12, base, stored); err == nil {
		t.Fatal("credential became readable without the encryption key")
	}
}
