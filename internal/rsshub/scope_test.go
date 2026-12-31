// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package rsshub

import (
	"testing"
)

func TestPrivateScopeUsesDeclaredBase(t *testing.T) {
	t.Setenv("FOLO_TRUSTED_RSSHUB_BASES", "http://127.0.0.1:3210/rsshub/")
	base, err := Base("http://127.0.0.1:3210/rsshub")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := InstanceScope(base, "local fixture")
	if err != nil || !scope.Private {
		t.Fatal("explicit RSSHub base must be trusted")
	}
	for _, outside := range []string{
		"http://127.0.0.1:3210/admin/",
		"http://127.0.0.1:3210/rsshub/../admin/",
		"http://127.0.0.1:3210/rsshub/%2e%2e/admin/",
		"http://127.0.0.1:3210/rsshub/%252e%252e/admin/",
		"http://127.0.0.1:3211/rsshub/",
	} {
		u, err := HTTPURL(outside)
		if err == nil && Within(u, base) {
			t.Errorf("allowed out-of-scope URL %q", outside)
		}
	}
	logical, err := Logical("rsshub://sample/topic/31?sort=asc")
	if err != nil {
		t.Fatal(err)
	}
	target, err := Resolve(logical, base)
	if err != nil || target.String() != "http://127.0.0.1:3210/rsshub/sample/topic/31?sort=asc" {
		t.Fatalf("invalid mapping: %v %v", target, err)
	}
}
