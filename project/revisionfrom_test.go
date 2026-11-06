// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"strings"
	"testing"
)

func TestImportResolveRevisionFrom(t *testing.T) {
	t.Parallel()

	const remote = "https://example.com/foo"
	imp := Import{
		Name:         "foo",
		Manifest:     "manifests/extended",
		Remote:       remote,
		RevisionFrom: "../base/foo",
	}

	testCases := []struct {
		name         string
		source       []Import
		wantRevision string
		wantErr      string
	}{
		{
			name: "matching import",
			source: []Import{
				{Name: "other", Manifest: "m", Remote: "https://example.com/other", Revision: "other_rev"},
				{Name: "foo", Manifest: "manifests/base", Remote: remote, Revision: "abc123"},
			},
			wantRevision: "abc123",
		},
		{
			name:    "missing import",
			source:  []Import{{Name: "other", Manifest: "m", Remote: remote, Revision: "abc123"}},
			wantErr: `has no import named "foo"`,
		},
		{
			name:    "different remote",
			source:  []Import{{Name: "foo", Manifest: "m", Remote: "https://example.com/fork", Revision: "abc123"}},
			wantErr: `has remote "https://example.com/fork"`,
		},
		{
			name:    "unpinned source",
			source:  []Import{{Name: "foo", Manifest: "m", Remote: remote, Revision: "HEAD"}},
			wantErr: "must point to an import with a literal revision",
		},
		{
			name:    "chained revisionfrom",
			source:  []Import{{Name: "foo", Manifest: "m", Remote: remote, RevisionFrom: "elsewhere"}},
			wantErr: "not another revisionfrom",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := imp
			err := got.ResolveRevisionFrom(&Manifest{Imports: tc.source})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ResolveRevisionFrom() error = %v, want error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRevisionFrom() error = %s", err)
			}
			if got.Revision != tc.wantRevision {
				t.Errorf("Revision = %q, want %q", got.Revision, tc.wantRevision)
			}
			if got.RevisionFrom != "" {
				t.Errorf("RevisionFrom = %q, want it cleared after resolution", got.RevisionFrom)
			}
		})
	}
}

func TestImportRevisionFromValidation(t *testing.T) {
	t.Parallel()

	_, err := ManifestFromBytes([]byte(`<manifest><imports>
  <import name="foo" manifest="m" remote="https://example.com/foo"
          revision="abc123" revisionfrom="../base/foo"/>
</imports></manifest>`))
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("ManifestFromBytes() error = %v, want mutually exclusive error", err)
	}

	_, err = ManifestFromBytes([]byte(`<manifest><overrides>
  <import name="foo" manifest="m" remote="https://example.com/foo"
          revisionfrom="../base/foo"/>
</overrides></manifest>`))
	if err == nil || !strings.Contains(err.Error(), "not supported in overrides") {
		t.Fatalf("ManifestFromBytes() error = %v, want overrides error", err)
	}
}
