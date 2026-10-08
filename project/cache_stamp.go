// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CacheStampFileName is the standard filename for the workspace cache verification stamp.
const CacheStampFileName = ".jiri_cache_hash"

// CurrentCacheStampFormatVersion is the current schema version of the cache stamp.
// When bumping this version, existing stamps with an older version will not match,
// allowing Jiri to sanitize destinations and update them to the new schema.
const CurrentCacheStampFormatVersion = 2

// CacheStampData represents the structured JSON metadata saved in `.jiri_cache_hash`.
//
// When packages are linked into a workspace directory, Jiri writes this metadata
// to record the destination path and the exact list of package instances that
// comprise the hardlink forest.
type CacheStampData struct {
	// FormatVersion identifies the schema version of the cache stamp.
	FormatVersion int `json:"format_version,omitempty"`
	// TargetPath records the workspace-relative path of the destination directory.
	TargetPath string `json:"target_path,omitempty"`
	// Instances lists the package instances linked into this destination.
	Instances []PackageCacheInstance `json:"instances,omitempty"`
}

// CacheStamp encapsulates reading, writing, matching, and detaching the workspace cache stamp.
//
// Every package destination directory in a workspace contains a `.jiri_cache_hash`
// stamp file when managed by the package cache. This stamp allows Jiri to determine
// whether the workspace directory is already up-to-date in sub-millisecond time
// without touching every file in the tree. Detaching a workspace (e.g. when opting out
// of the package cache) is performed by removing this stamp.
type CacheStamp struct {
	dir string
}

// NewCacheStamp returns a new CacheStamp for the given workspace directory.
func NewCacheStamp(dir string) CacheStamp {
	return CacheStamp{dir: dir}
}

// Path returns the absolute path to the stamp file.
func (s CacheStamp) Path() string {
	return filepath.Join(s.dir, CacheStampFileName)
}

// Exists checks if the stamp file exists on disk.
func (s CacheStamp) Exists() bool {
	_, err := os.Stat(s.Path())
	return err == nil
}

// Remove deletes the stamp file (detachment). Returns true if it existed and was removed.
func (s CacheStamp) Remove() bool {
	// Capturing and restoring the directory's modification time (mtime) prevents
	// build systems (such as GN and Ninja) from invalidating actions that take
	// the prebuilt directory itself as an input (e.g. prebuilt_python_dir).
	dirFi, err := os.Stat(s.dir)
	removed := os.Remove(s.Path()) == nil
	if removed && err == nil {
		_ = os.Chtimes(s.dir, dirFi.ModTime(), dirFi.ModTime())
	}
	return removed
}

// ReadData reads and parses the stamp file, supporting both the structured JSON format
// and the legacy plain-text format (raw hash or single instance ID).
func (s CacheStamp) ReadData() (*CacheStampData, string, error) {
	bytes, err := os.ReadFile(s.Path())
	if err != nil {
		return nil, "", err
	}
	raw := strings.TrimSpace(string(bytes))
	if raw == "" {
		return nil, "", fmt.Errorf("empty cache stamp at %s", s.Path())
	}

	if strings.HasPrefix(raw, "{") {
		var data CacheStampData
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			return nil, "", fmt.Errorf("failed to unmarshal cache stamp %s: %w", s.Path(), err)
		}
		return &data, raw, nil
	}

	return nil, raw, nil
}

// MatchesInstances checks if the stamp file on disk lists the exact instances
// expected for dest, regardless of the stamp format version.
//
// Destinations or stamps with zero instances never match. A stamp or destination with
// zero instances indicates a corrupted stamp or an unpopulated destination, so it is
// never treated as up-to-date or safely matching.
func (s CacheStamp) MatchesInstances(dest WorkspaceDestination) bool {
	if len(dest.Instances) == 0 {
		return false
	}
	data, raw, err := s.ReadData()
	if err != nil {
		return false
	}
	if data != nil {
		if len(data.Instances) != len(dest.Instances) {
			return false
		}
		if data.TargetPath != "" && filepath.Clean(data.TargetPath) != filepath.Clean(dest.RelPath) {
			return false
		}
		// Multi-package destinations may collect instances in varying order depending on
		// manifest parsing or inclusion order. Use multiset counting instead of strict
		// positional index matching to prevent false-negative mismatches when the exact
		// same instances are present in different order, while correctly rejecting duplicate
		// instance ID mismatches.
		instCounts := make(map[string]int, len(data.Instances))
		for _, inst := range data.Instances {
			instCounts[inst.InstanceID]++
		}
		for _, inst := range dest.Instances {
			if instCounts[inst.InstanceID] <= 0 {
				return false
			}
			instCounts[inst.InstanceID]--
		}
		return true
	}

	// Legacy fallback: match raw string against target hash or single instance ID
	return raw == dest.TargetHash() || (len(dest.Instances) == 1 && raw == dest.Instances[0].InstanceID)
}

// MatchesDestination checks if the stamp file on disk matches the expected WorkspaceDestination
// and satisfies CurrentCacheStampFormatVersion.
func (s CacheStamp) MatchesDestination(dest WorkspaceDestination) bool {
	data, _, err := s.ReadData()
	if err != nil || data == nil || data.FormatVersion < CurrentCacheStampFormatVersion {
		return false
	}
	return s.MatchesInstances(dest)
}

// Write writes the destination metadata atomically to disk using the structured JSON format.
func (s CacheStamp) Write(dest WorkspaceDestination) error {
	// Capturing and restoring the directory's modification time (mtime) prevents
	// build systems from detecting directory timestamp changes when stamps are written.
	dirFi, statErr := os.Stat(s.dir)
	data := CacheStampData{
		FormatVersion: CurrentCacheStampFormatVersion,
		TargetPath:    dest.RelPath,
		Instances:     dest.Instances,
	}
	bytes, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}

	tmpFile := s.Path() + ".tmp"
	if err := os.WriteFile(tmpFile, append(bytes, '\n'), 0644); err != nil {
		os.Remove(tmpFile)
		return err
	}
	if err := os.Rename(tmpFile, s.Path()); err != nil {
		os.Remove(tmpFile)
		return err
	}
	if statErr == nil {
		_ = os.Chtimes(s.dir, dirFi.ModTime(), dirFi.ModTime())
	}
	return nil
}
