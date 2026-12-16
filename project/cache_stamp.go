// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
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
	// Virtualized indicates whether the destination was materialized as 0-byte casfs
	// placeholder files with casfs.ari_size metadata ("rbe-casfs") rather than physical files.
	Virtualized bool `json:"virtualized,omitempty"`
	// CasfsARIs maps destination-relative file paths to their "rbe:<sha256>:<size>:<size>"
	// casfs.ari_size descriptors when Virtualized is true.
	CasfsARIs map[string]string `json:"casfs_aris,omitempty"`
	// DereferencedCacheSymlinks records that symlinks into the package cache's
	// .cipd/pkgs store were materialized into the files they point at.
	// Physical destinations linked without this, e.g. by an older Jiri, may
	// still contain symlinks into the cache, so they don't match.
	DereferencedCacheSymlinks bool `json:"dereferenced_cache_symlinks,omitempty"`
}

// CacheStamp encapsulates reading, writing, and matching the workspace cache stamp.
//
// Every package destination directory in a workspace contains a `.jiri_cache_hash`
// stamp file when managed by the package cache. This stamp allows Jiri to determine
// whether the workspace directory is already up-to-date in sub-millisecond time
// without touching every file in the tree.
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

// ReadData reads, parses, and validates the structured JSON stamp file.
func (s CacheStamp) ReadData() (*CacheStampData, error) {
	bytes, err := os.ReadFile(s.Path())
	if err != nil {
		return nil, err
	}
	var data CacheStampData
	if err := json.Unmarshal(bytes, &data); err != nil {
		return nil, fmt.Errorf("failed to unmarshal cache stamp %s: %w", s.Path(), err)
	}
	if data.FormatVersion < CurrentCacheStampFormatVersion {
		return nil, fmt.Errorf("outdated cache stamp format version %d at %s (want %d)", data.FormatVersion, s.Path(), CurrentCacheStampFormatVersion)
	}
	return &data, nil
}

// MatchesDestination checks if the stamp file on disk matches the expected WorkspaceDestination
// and satisfies CurrentCacheStampFormatVersion.
//
// Destinations or stamps with zero instances never match. A stamp or destination with
// zero instances indicates a corrupted stamp or an unpopulated destination, so it is
// never treated as up-to-date or safely matching.
func (s CacheStamp) MatchesDestination(dest WorkspaceDestination) bool {
	return s.MatchesDestinationMode(dest, false)
}

// cacheStampMatchHeader contains only the fields needed to verify whether a stamp
// matches a WorkspaceDestination, avoiding unmarshaling CasfsARIs on warm stamp checks.
type cacheStampMatchHeader struct {
	FormatVersion             int                    `json:"format_version,omitempty"`
	TargetPath                string                 `json:"target_path,omitempty"`
	Instances                 []PackageCacheInstance `json:"instances,omitempty"`
	Virtualized               bool                   `json:"virtualized,omitempty"`
	DereferencedCacheSymlinks bool                   `json:"dereferenced_cache_symlinks,omitempty"`
}

// MatchesDestinationMode checks if the stamp file on disk matches the expected
// WorkspaceDestination, format version, and virtualization mode (physical vs rbe-casfs).
func (s CacheStamp) MatchesDestinationMode(dest WorkspaceDestination, virtualized bool) bool {
	return s.matches(dest, virtualized, true)
}

// matchesExceptDereferencedCacheSymlinks is like MatchesDestination, but also
// matches physical stamps that lack DereferencedCacheSymlinks.
func (s CacheStamp) matchesExceptDereferencedCacheSymlinks(dest WorkspaceDestination) bool {
	return s.matches(dest, false, false)
}

func (s CacheStamp) matches(dest WorkspaceDestination, virtualized, requireDereferenced bool) bool {
	if len(dest.Instances) == 0 {
		return false
	}
	bytes, err := os.ReadFile(s.Path())
	if err != nil {
		return false
	}
	var data cacheStampMatchHeader
	if err := json.Unmarshal(bytes, &data); err != nil {
		return false
	}
	if data.FormatVersion < CurrentCacheStampFormatVersion {
		return false
	}
	if data.Virtualized != virtualized {
		return false
	}
	if requireDereferenced && !virtualized && !data.DereferencedCacheSymlinks {
		return false
	}
	if len(data.Instances) != len(dest.Instances) {
		return false
	}
	if filepath.Clean(data.TargetPath) != filepath.Clean(dest.RelPath) {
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

// Write writes the destination metadata atomically to disk using the structured JSON format.
func (s CacheStamp) Write(dest WorkspaceDestination) error {
	return s.WriteWithMode(dest, false, nil)
}

// WriteWithMode writes the destination metadata (including virtualization mode and optional
// casfs.ari_size descriptors) atomically to disk using the structured JSON format.
func (s CacheStamp) WriteWithMode(dest WorkspaceDestination, virtualized bool, casfsARIs map[string]string) error {
	// Capturing and restoring the directory's modification time (mtime) prevents
	// build systems from detecting directory timestamp changes when stamps are written.
	dirFi, statErr := os.Stat(s.dir)
	data := CacheStampData{
		FormatVersion:             CurrentCacheStampFormatVersion,
		TargetPath:                dest.RelPath,
		Instances:                 dest.Instances,
		Virtualized:               virtualized,
		CasfsARIs:                 casfsARIs,
		DereferencedCacheSymlinks: !virtualized,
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

// NeedsTTLRefresh reports whether the stamp file's modification time is at least
// maxAge older than now (or if maxAge <= 0 or the stamp file cannot be stat'd).
func (s CacheStamp) NeedsTTLRefresh(maxAge time.Duration, now time.Time) bool {
	if maxAge <= 0 {
		return true
	}
	fi, err := os.Stat(s.Path())
	if err != nil {
		return true
	}
	return now.Sub(fi.ModTime()) >= maxAge
}

// Touch updates the access and modification time of the stamp file to now.
func (s CacheStamp) Touch(now time.Time) error {
	return os.Chtimes(s.Path(), now, now)
}
