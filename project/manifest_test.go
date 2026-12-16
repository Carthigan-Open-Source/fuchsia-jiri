// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"testing"
)

func TestPackageKeyLessStrictWeakOrdering(t *testing.T) {
	t.Parallel()
	// Verify asymmetry: we must not have both a.Less(b) and b.Less(a) be true.
	// This was a problem when a.path > b.path but a.name < b.name.
	// For example:
	// a = {path: "dir2", name: "pkg1"}
	// b = {path: "dir1", name: "pkg2"}
	//
	// We want to ensure that:
	// a.Less(b) is false
	// b.Less(a) is true (since b.path < a.path)

	a := PackageKey{path: "dir2", name: "pkg1"}
	b := PackageKey{path: "dir1", name: "pkg2"}

	if a.Less(b) && b.Less(a) {
		t.Errorf("Strict weak ordering asymmetry violated for %v and %v: both Less(a,b) and Less(b,a) are true", a, b)
	}

	// Also test reflexivity (should be false)
	if a.Less(a) {
		t.Errorf("Strict weak ordering reflexivity violated: a.Less(a) is true")
	}

	// Test transitivity
	// if a < b and b < c, then a < c
	c := PackageKey{path: "dir3", name: "pkg0"}

	// Verify b < a
	if b.Less(a) && a.Less(c) {
		if !b.Less(c) {
			t.Errorf("Transitivity violated for %v, %v, %v", b, a, c)
		}
	}

	// General test for transitivity and asymmetry with multiple keys
	keys := []PackageKey{
		{path: "a", name: "b"},
		{path: "b", name: "a"},
		{path: "a", name: "a"},
		{path: "b", name: "b"},
		{path: "", name: "a"},
		{path: "a", name: ""},
	}

	for _, k1 := range keys {
		for _, k2 := range keys {
			// Reflexivity
			if k1 == k2 {
				if k1.Less(k2) {
					t.Errorf("Reflexivity violated: %v Less %v", k1, k2)
				}
				continue
			}

			// Asymmetry
			if k1.Less(k2) && k2.Less(k1) {
				t.Errorf("Asymmetry violated: %v Less %v AND %v Less %v", k1, k2, k2, k1)
			}

			// Transitivity
			for _, k3 := range keys {
				if k1.Less(k2) && k2.Less(k3) {
					if !k1.Less(k3) {
						t.Errorf("Transitivity violated: %v Less %v AND %v Less %v BUT NOT %v Less %v", k1, k2, k2, k3, k1, k3)
					}
				}
			}
		}
	}
}
