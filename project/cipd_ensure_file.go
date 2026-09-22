// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"fmt"
	"os"
)

// CIPDEnsureFile represents a CIPD ensure file specification in memory,
// declaring all package instances to be verified and downloaded by CIPD.
//
// When synchronizing the shared package cache across worktrees, Jiri generates
// a master ensure file containing the union of all required package instances.
// Each instance is mapped to `@Subdir instances/<instance_id>`, ensuring that
// CIPD installs every package instance into its own isolated, content-addressed
// cache directory.
type CIPDEnsureFile struct {
	instances []PackageCacheInstance
	seen      map[string]bool
}

// NewCIPDEnsureFile initializes an empty CIPDEnsureFile.
func NewCIPDEnsureFile() *CIPDEnsureFile {
	return &CIPDEnsureFile{
		seen: make(map[string]bool),
	}
}

// AddInstance appends a package instance to the ensure specification if not already present.
func (f *CIPDEnsureFile) AddInstance(inst PackageCacheInstance) {
	if f.seen[inst.InstanceID] {
		return
	}
	f.seen[inst.InstanceID] = true
	f.instances = append(f.instances, inst)
}

// AddDestination adds all package instances required by a workspace destination.
func (f *CIPDEnsureFile) AddDestination(dest WorkspaceDestination) {
	for _, inst := range dest.Instances {
		f.AddInstance(inst)
	}
}

// Instances returns the list of unique package instances in this ensure file.
func (f *CIPDEnsureFile) Instances() []PackageCacheInstance {
	return f.instances
}

// Write serializes the CIPD ensure file to the specified path on disk.
// If paranoidMode is true, it emits "$ParanoidMode CheckPresence" to force CIPD integrity verification.
func (f *CIPDEnsureFile) Write(path string, paranoidMode bool) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		cerr := file.Close()
		if err == nil {
			err = cerr
		}
	}()

	// CIPD header directives
	if paranoidMode {
		if _, err = file.WriteString("$ParanoidMode CheckPresence\n\n"); err != nil {
			return err
		}
	}

	for _, inst := range f.instances {
		if _, err = fmt.Fprintf(file, "@Subdir %s\n", inst.Subdir()); err != nil {
			return err
		}
		if _, err = fmt.Fprintf(file, "%s %s\n", inst.Name, inst.InstanceID); err != nil {
			return err
		}
	}
	return nil
}
