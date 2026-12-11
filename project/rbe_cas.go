// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cipd"
)

// CasfsARISizeXattr is the extended attribute name recognized by casfs to bind
// an empty file inode to a lazy RBE CAS artifact ("rbe:<sha256>:<size>:<size>").
const CasfsARISizeXattr = "casfs.ari_size"

const (
	abfsRBEReqPrefix  = "cipd-rbe-req:v1:"
	abfsRBETreePrefix = "cipd-rbe-tree:v1:"
)

// EmptyDirectoryDigest is the canonical SHA-256 digest of an empty REAPI v2 Directory message.
var EmptyDirectoryDigest = RBEDigest{
	Hash:      "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	SizeBytes: 0,
}

// RBEDigest represents a build.bazel.remote.execution.v2.Digest message.
type RBEDigest struct {
	Hash      string
	SizeBytes int64
}

// String formats the digest as "<hash>/<size_bytes>".
func (d RBEDigest) String() string {
	return fmt.Sprintf("%s/%d", d.Hash, d.SizeBytes)
}

// DigestBytes computes the SHA-256 RBEDigest of data.
func DigestBytes(data []byte) RBEDigest {
	sum := sha256.Sum256(data)
	return RBEDigest{
		Hash:      hex.EncodeToString(sum[:]),
		SizeBytes: int64(len(data)),
	}
}

// DigestFile computes the SHA-256 RBEDigest of the file at path by streaming
// its contents without loading the entire file into memory.
func DigestFile(path string) (RBEDigest, error) {
	f, err := os.Open(path)
	if err != nil {
		return RBEDigest{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return RBEDigest{}, err
	}
	return RBEDigest{
		Hash:      hex.EncodeToString(h.Sum(nil)),
		SizeBytes: n,
	}, nil
}

// SynthesizeABFSMapKey constructs a deterministic Git blob ("blob <len>\x00cipd-rbe-req:v1:<pkgName>:<instanceID>")
// and returns the raw Git object bytes alongside its 40-character hex SHA-1 digest.
//
// Because abfs-maps (AddMapResult / MapResults) maps 20-byte Git SHA-1 object hashes,
// this request blob acts as the content-addressed lookup key for a CIPD package instance
// without requiring RBE ActionCache write permissions.
func SynthesizeABFSMapKey(pkgName, instanceID string) (reqGitObject []byte, fromHash string) {
	payload := abfsRBEReqPrefix + pkgName + ":" + instanceID
	reqGitObject = encodeGitBlob([]byte(payload))
	sum := sha1.Sum(reqGitObject)
	return reqGitObject, hex.EncodeToString(sum[:])
}

// EncodeRBEResultGitBlob encodes an RBETree's SHA-256 digest and byte size into a Git blob
// ("blob <len>\x00cipd-rbe-tree:v1:<sha256>:<size_bytes>") and returns the raw Git object
// bytes alongside its 40-character hex SHA-1 digest for storage as the target of AddMapResult.
func EncodeRBEResultGitBlob(treeDigest RBEDigest) (respGitObject []byte, toHash string) {
	payload := abfsRBETreePrefix + treeDigest.Hash + ":" + strconv.FormatInt(treeDigest.SizeBytes, 10)
	respGitObject = encodeGitBlob([]byte(payload))
	sum := sha1.Sum(respGitObject)
	return respGitObject, hex.EncodeToString(sum[:])
}

// DecodeRBEResultGitBlob parses an RBEDigest from either a framed Git blob
// ("blob <len>\x00cipd-rbe-tree:v1:<sha256>:<size>") or a raw payload string.
func DecodeRBEResultGitBlob(gitObjectOrPayload []byte) (RBEDigest, error) {
	payload := gitObjectOrPayload
	if bytes.HasPrefix(payload, []byte("blob ")) {
		if idx := bytes.IndexByte(payload, 0); idx >= 0 {
			payload = payload[idx+1:]
		}
	}
	str := strings.TrimSpace(string(payload))
	if !strings.HasPrefix(str, abfsRBETreePrefix) {
		return RBEDigest{}, fmt.Errorf("invalid RBE result blob payload %q: missing %q prefix", str, abfsRBETreePrefix)
	}
	rest := strings.TrimPrefix(str, abfsRBETreePrefix)
	hash, sizeStr, ok := strings.Cut(rest, ":")
	if !ok || len(hash) != 64 {
		return RBEDigest{}, fmt.Errorf("invalid RBE result blob payload %q: expected 64-char sha256 and size", str)
	}
	sizeBytes, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || sizeBytes < 0 {
		return RBEDigest{}, fmt.Errorf("invalid RBE result blob size in %q: %w", str, err)
	}
	d := RBEDigest{
		Hash:      hash,
		SizeBytes: sizeBytes,
	}
	if err := d.Validate(); err != nil {
		return RBEDigest{}, fmt.Errorf("invalid RBE result blob digest in %q: %w", str, err)
	}
	return d, nil
}

func encodeGitBlob(payload []byte) []byte {
	return fmt.Appendf(nil, "blob %d\x00%s", len(payload), payload)
}

// MarshalProto serializes RBEDigest in canonical REAPI v2 protobuf wire format.
func (d RBEDigest) MarshalProto() []byte {
	var b []byte
	b = appendProtoString(b, 1, d.Hash)
	b = appendProtoInt64(b, 2, d.SizeBytes)
	return b
}

// UnmarshalRBEDigest decodes a build.bazel.remote.execution.v2.Digest from protobuf wire bytes.
func UnmarshalRBEDigest(data []byte) (RBEDigest, error) {
	var out RBEDigest
	err := walkProtoFields(data, func(fieldNum int, wireType int, val uint64, raw []byte) error {
		switch fieldNum {
		case 1:
			if wireType != 2 {
				return fmt.Errorf("RBEDigest.hash invalid wire type %d", wireType)
			}
			out.Hash = string(raw)
		case 2:
			if wireType != 0 {
				return fmt.Errorf("RBEDigest.size_bytes invalid wire type %d", wireType)
			}
			out.SizeBytes = int64(val)
		}
		return nil
	})
	if err != nil {
		return RBEDigest{}, err
	}
	if err := out.Validate(); err != nil {
		return RBEDigest{}, err
	}
	return out, nil
}

// RBEFileNode represents a file entry inside an RBEDirectory.
type RBEFileNode struct {
	Name         string    `json:"name"`
	Digest       RBEDigest `json:"digest"`
	IsExecutable bool      `json:"is_executable,omitempty"`
}

// RBESymlinkNode represents a symbolic link entry inside an RBEDirectory.
type RBESymlinkNode struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

// RBEDirectory represents a directory node inside an RBETree.
type RBEDirectory struct {
	Name        string           `json:"name,omitempty"`
	Files       []RBEFileNode    `json:"files,omitempty"`
	Directories []RBEDirectory   `json:"directories,omitempty"`
	Symlinks    []RBESymlinkNode `json:"symlinks,omitempty"`
}

// RBETree represents the directory tree manifest of an unpacked CIPD package instance.
type RBETree struct {
	Root RBEDirectory `json:"root"`
}

// MarshalJSONBytes serializes RBETree deterministically as JSON bytes.
func (t *RBETree) MarshalJSONBytes() []byte {
	b, _ := json.Marshal(t)
	return b
}

// UnmarshalRBETree decodes and validates an RBETree from JSON bytes.
func UnmarshalRBETree(data []byte) (*RBETree, error) {
	var raw struct {
		Root *RBEDirectory `json:"root"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw.Root == nil {
		return nil, fmt.Errorf("invalid RBETree JSON: missing required \"root\" field")
	}
	out := &RBETree{Root: *raw.Root}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

// Validate checks that d.Hash is a 64-character lowercase hexadecimal SHA-256 string
// and d.SizeBytes is non-negative.
func (d RBEDigest) Validate() error {
	if len(d.Hash) != 64 {
		return fmt.Errorf("invalid RBEDigest hash length %d (%q): want 64 hex chars", len(d.Hash), d.Hash)
	}
	for i := 0; i < len(d.Hash); i++ {
		c := d.Hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return fmt.Errorf("invalid RBEDigest hash %q: must be lowercase hex", d.Hash)
		}
	}
	if d.SizeBytes < 0 {
		return fmt.Errorf("invalid RBEDigest negative size %d for %s", d.SizeBytes, d.Hash)
	}
	return nil
}

func validateRBETreeEntryName(name string) error {
	if name == "" || name == "." || name == ".." || name == ".cipd" || name == CacheStampFileName || name == CacheStampFileName+".tmp" {
		return fmt.Errorf("invalid RBETree entry name %q", name)
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid RBETree entry name %q: contains path separator or NUL", name)
	}
	return nil
}

const (
	maxRBETreeSymlinkHops = 40
	maxCIPDSymlinkHops    = 16
)

func pathContainsCIPDComponent(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), ".cipd")
}

func splitSymlinkTargetComponents(target string) []string {
	var parts []string
	for _, part := range strings.FieldsFunc(target, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

func validateRBETreeSymlinkResolution(symRel string, symlinks map[string]string) error {
	origTarget := symlinks[symRel]
	curRel := filepath.Dir(symRel)
	if curRel == "." {
		curRel = ""
	}
	queue := splitSymlinkTargetComponents(origTarget)
	hops := 1

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == ".." {
			if curRel == "" {
				return fmt.Errorf("symlink %q target %q escapes destination directory", symRel, origTarget)
			}
			parent := filepath.Dir(curRel)
			if parent == "." {
				curRel = ""
			} else {
				curRel = parent
			}
			continue
		}
		nextRel := comp
		if curRel != "" {
			nextRel = filepath.Join(curRel, comp)
		}
		if nextTarget, isSym := symlinks[nextRel]; isSym {
			hops++
			if hops > maxRBETreeSymlinkHops {
				return fmt.Errorf("symlink %q target %q exceeds maximum symlink hops (%d) or contains a cycle", symRel, origTarget, maxRBETreeSymlinkHops)
			}
			nextParts := splitSymlinkTargetComponents(nextTarget)
			queue = append(nextParts, queue...)
			continue
		}
		curRel = nextRel
	}
	return nil
}

// Validate verifies structural, digest, and path-confinement invariants on an RBETree.
func (t *RBETree) Validate() error {
	if t == nil {
		return fmt.Errorf("RBETree is nil")
	}
	if t.Root.Name != "" {
		return fmt.Errorf("invalid RBETree root directory name %q: must be empty", t.Root.Name)
	}
	symlinks := make(map[string]string)
	var symlinkOrder []string

	var validateDir func(relDir string, dir RBEDirectory) error
	validateDir = func(relDir string, dir RBEDirectory) error {
		seenNames := make(map[string]bool, len(dir.Files)+len(dir.Symlinks)+len(dir.Directories))
		for _, f := range dir.Files {
			if err := validateRBETreeEntryName(f.Name); err != nil {
				return err
			}
			if seenNames[f.Name] {
				return fmt.Errorf("duplicate RBETree entry %q in %q", f.Name, relDir)
			}
			seenNames[f.Name] = true
			if err := f.Digest.Validate(); err != nil {
				return fmt.Errorf("invalid file digest for %q: %w", f.Name, err)
			}
		}
		for _, sym := range dir.Symlinks {
			if err := validateRBETreeEntryName(sym.Name); err != nil {
				return err
			}
			if seenNames[sym.Name] {
				return fmt.Errorf("duplicate RBETree entry %q in %q", sym.Name, relDir)
			}
			seenNames[sym.Name] = true
			if sym.Target == "" || strings.ContainsRune(sym.Target, '\x00') {
				return fmt.Errorf("invalid symlink target %q for %q", sym.Target, sym.Name)
			}
			if filepath.IsAbs(sym.Target) || strings.HasPrefix(sym.Target, "/") || strings.HasPrefix(sym.Target, "\\") {
				return fmt.Errorf("symlink %q has absolute target %q", sym.Name, sym.Target)
			}
			if pathContainsCIPDComponent(sym.Target) {
				return fmt.Errorf("symlink %q target %q references internal .cipd directory", sym.Name, sym.Target)
			}
			resolvedRel := filepath.Clean(filepath.Join(relDir, sym.Target))
			if resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("symlink %q target %q escapes destination directory", sym.Name, sym.Target)
			}
			symRel := sym.Name
			if relDir != "" {
				symRel = filepath.Join(relDir, sym.Name)
			}
			symlinks[symRel] = sym.Target
			symlinkOrder = append(symlinkOrder, symRel)
		}
		for _, sub := range dir.Directories {
			if err := validateRBETreeEntryName(sub.Name); err != nil {
				return err
			}
			if seenNames[sub.Name] {
				return fmt.Errorf("duplicate RBETree entry %q in %q", sub.Name, relDir)
			}
			seenNames[sub.Name] = true
			childRel := sub.Name
			if relDir != "" {
				childRel = filepath.Join(relDir, sub.Name)
			}
			if err := validateDir(childRel, sub); err != nil {
				return err
			}
		}
		return nil
	}
	if err := validateDir("", t.Root); err != nil {
		return err
	}
	for _, symRel := range symlinkOrder {
		if err := validateRBETreeSymlinkResolution(symRel, symlinks); err != nil {
			return err
		}
	}
	return nil
}

// FileDigests returns the deduplicated, deterministically sorted list of file digests in the tree.
func (t *RBETree) FileDigests() []RBEDigest {
	seen := make(map[RBEDigest]bool)
	var digests []RBEDigest
	var collect func(dir RBEDirectory)
	collect = func(dir RBEDirectory) {
		for _, f := range dir.Files {
			if !seen[f.Digest] {
				seen[f.Digest] = true
				digests = append(digests, f.Digest)
			}
		}
		for _, sub := range dir.Directories {
			collect(sub)
		}
	}
	collect(t.Root)
	slices.SortFunc(digests, compareDigests)
	return digests
}

func compareDigests(a, b RBEDigest) int {
	if c := cmp.Compare(a.Hash, b.Hash); c != 0 {
		return c
	}
	return cmp.Compare(a.SizeBytes, b.SizeBytes)
}

// BuildTreeFromInstanceDir walks an unpacked CIPD instance directory (skipping
// .cipd metadata and .jiri_cache_hash stamps) and builds a canonical RBETree
// along with a map of all content-addressed file blobs.
func BuildTreeFromInstanceDir(instDir string) (*RBETree, map[RBEDigest][]byte, error) {
	tree, filePaths, err := BuildTreeAndFilePathsFromInstanceDir(instDir)
	if err != nil {
		return nil, nil, err
	}
	blobs := make(map[RBEDigest][]byte, len(filePaths))
	for d, p := range filePaths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, nil, err
		}
		blobs[d] = data
	}
	return tree, blobs, nil
}

func isInsideCIPDDir(cleanInstDir, absPath string) bool {
	relToInst, err := filepath.Rel(cleanInstDir, filepath.Clean(absPath))
	if err != nil {
		return false
	}
	return relToInst == ".cipd" || strings.HasPrefix(relToInst, ".cipd"+string(filepath.Separator))
}

func shouldDereferenceCIPDSymlink(cleanInstDir, curAbsDir, logicalRelDir, target string) (string, bool) {
	resolvedTarget := target
	if !filepath.IsAbs(target) {
		resolvedTarget = filepath.Clean(filepath.Join(curAbsDir, target))
		if _, err := os.Lstat(resolvedTarget); err != nil && isInsideCIPDDir(cleanInstDir, curAbsDir) {
			logicalCandidate := filepath.Clean(filepath.Join(cleanInstDir, logicalRelDir, target))
			if isInsideCIPDDir(cleanInstDir, logicalCandidate) {
				if _, lErr := os.Lstat(logicalCandidate); lErr == nil {
					resolvedTarget = logicalCandidate
				}
			}
		}
	} else {
		resolvedTarget = filepath.Clean(target)
	}
	if !isInsideCIPDDir(cleanInstDir, resolvedTarget) {
		return "", false
	}
	if !isInsideCIPDDir(cleanInstDir, curAbsDir) {
		return resolvedTarget, true
	}
	if filepath.IsAbs(target) || pathContainsCIPDComponent(target) {
		return resolvedTarget, true
	}
	relFromRoot := filepath.Clean(filepath.Join(logicalRelDir, target))
	if relFromRoot == ".." || strings.HasPrefix(relFromRoot, ".."+string(filepath.Separator)) {
		return resolvedTarget, true
	}
	return "", false
}

// BuildTreeAndFilePathsFromInstanceDir walks an unpacked CIPD instance directory
// (skipping .cipd metadata and .jiri_cache_hash stamps), computes streaming SHA-256
// digests via DigestFile without holding all unpacked file bytes in memory, and
// returns the canonical RBETree along with a map from file RBEDigest to on-disk path.
func BuildTreeAndFilePathsFromInstanceDir(instDir string) (*RBETree, map[RBEDigest]string, error) {
	filePaths := make(map[RBEDigest]string)
	cleanInstDir := filepath.Clean(instDir)

	var buildDir func(absDir, logicalRelDir string) (RBEDirectory, error)
	buildDir = func(absDir, logicalRelDir string) (RBEDirectory, error) {
		entries, err := os.ReadDir(absDir)
		if err != nil {
			return RBEDirectory{}, err
		}
		slices.SortFunc(entries, func(a, b os.DirEntry) int {
			return cmp.Compare(a.Name(), b.Name())
		})

		var dir RBEDirectory
		for _, entry := range entries {
			name := entry.Name()
			if name == ".cipd" || name == CacheStampFileName || name == CacheStampFileName+".tmp" {
				continue
			}
			fullPath := filepath.Join(absDir, name)
			info, err := entry.Info()
			if err != nil {
				return RBEDirectory{}, err
			}
			mode := info.Mode()

			for hop := 0; mode&os.ModeSymlink != 0; hop++ {
				target, err := os.Readlink(fullPath)
				if err != nil {
					return RBEDirectory{}, err
				}
				resolvedTarget, deref := shouldDereferenceCIPDSymlink(cleanInstDir, filepath.Dir(fullPath), logicalRelDir, target)
				if !deref {
					break
				}
				if hop >= maxCIPDSymlinkHops {
					return RBEDirectory{}, fmt.Errorf("too many .cipd symlink hops (%d) resolving %s", maxCIPDSymlinkHops, fullPath)
				}
				targetInfo, lstatErr := os.Lstat(resolvedTarget)
				if lstatErr != nil {
					return RBEDirectory{}, fmt.Errorf("broken .cipd symlink %s -> %s: %w", fullPath, target, lstatErr)
				}
				info = targetInfo
				mode = info.Mode()
				fullPath = resolvedTarget
			}

			switch {
			case mode&os.ModeSymlink != 0:
				target, err := os.Readlink(fullPath)
				if err != nil {
					return RBEDirectory{}, err
				}
				dir.Symlinks = append(dir.Symlinks, RBESymlinkNode{
					Name:   name,
					Target: target,
				})
			case mode.IsDir():
				childLogicalRel := name
				if logicalRelDir != "" {
					childLogicalRel = filepath.Join(logicalRelDir, name)
				}
				childDir, err := buildDir(fullPath, childLogicalRel)
				if err != nil {
					return RBEDirectory{}, err
				}
				childDir.Name = name
				dir.Directories = append(dir.Directories, childDir)
			case mode.IsRegular():
				d, err := DigestFile(fullPath)
				if err != nil {
					return RBEDirectory{}, err
				}
				if _, exists := filePaths[d]; !exists {
					filePaths[d] = fullPath
				}
				dir.Files = append(dir.Files, RBEFileNode{
					Name:         name,
					Digest:       d,
					IsExecutable: mode&0111 != 0,
				})
			}
		}
		return dir, nil
	}

	rootDir, err := buildDir(cleanInstDir, "")
	if err != nil {
		return nil, nil, err
	}

	tree := &RBETree{
		Root: rootDir,
	}
	if err := tree.Validate(); err != nil {
		return nil, nil, err
	}
	return tree, filePaths, nil
}

// ABFSARICachePath returns the local casfs/cacheman ARI backing file path
// (<abfsCacheDir>/aris/<sha1[:3]>/<sha1[3:]>, where sha1 = SHA-1("rbe:<sha256>:<size>"))
// for an RBE CAS file digest.
func ABFSARICachePath(abfsCacheDir string, d RBEDigest) string {
	ariKey := fmt.Sprintf("rbe:%s:%d", d.Hash, d.SizeBytes)
	sum := sha1.Sum([]byte(ariKey))
	sha1Hex := hex.EncodeToString(sum[:])
	return filepath.Join(abfsCacheDir, "aris", sha1Hex[:3], sha1Hex[3:])
}

// MaterializeRBETreeVirtual materializes an RBETree into destDir on a casfs mount
// using 0-byte placeholder files and the "casfs.ari_size" extended attribute
// ("rbe:<sha256>:<size>:<size>").
//
// In casfs (fxrev.dev/1892574), cas_type_ari inodes bound with
// "rbe:<sha256>:<size>:<size>" automatically expose read-only
// "casfs.rbe_ari_hash" (64-char hex SHA-256) and "casfs.rbe_ari_bin_hash"
// (32-byte binary SHA-256) xattrs, allowing build tools to read prebuilt input
// digests in O(1) without hydrating or hashing file contents on the workstation.
var (
	allowNonCasfsXattrFallbackMu sync.Mutex
	allowNonCasfsXattrFallback   = false
)

// SetAllowNonCasfsXattrFallbackForTest overrides whether defaultSetCasfsXattr
// permits falling back to user.casfs.ari_size when running outside a casfs FUSE
// mount, returning a restore function.
func SetAllowNonCasfsXattrFallbackForTest(allow bool) (restore func()) {
	allowNonCasfsXattrFallbackMu.Lock()
	prev := allowNonCasfsXattrFallback
	allowNonCasfsXattrFallback = allow
	allowNonCasfsXattrFallbackMu.Unlock()
	return func() {
		allowNonCasfsXattrFallbackMu.Lock()
		allowNonCasfsXattrFallback = prev
		allowNonCasfsXattrFallbackMu.Unlock()
	}
}

func defaultSetCasfsXattr(path, attr string, data []byte) error {
	err := sysSetxattr(path, attr, data, 0)
	if err == nil {
		return nil
	}
	allowNonCasfsXattrFallbackMu.Lock()
	allowFallback := allowNonCasfsXattrFallback
	allowNonCasfsXattrFallbackMu.Unlock()
	if allowFallback && (errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP)) {
		// Outside a casfs FUSE mount during unit tests (e.g. on standard Linux ext4/tmpfs),
		// the kernel VFS only accepts the "user." xattr namespace or may disable xattrs on tmpfs.
		err = sysSetxattr(path, "user."+attr, data, 0)
		if errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP) {
			return nil
		}
	}
	return err
}

func containsNestedCacheStamp(dir string) bool {
	if NewCacheStamp(dir).Exists() {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if containsNestedCacheStamp(filepath.Join(dir, entry.Name())) {
			return true
		}
	}
	return false
}

func MaterializeRBETreeVirtual(destDir string, tree *RBETree, setXattr func(path, attr string, data []byte) error) error {
	if err := tree.Validate(); err != nil {
		return err
	}
	if setXattr == nil {
		setXattr = defaultSetCasfsXattr
	}

	var materializeDir func(curDir string, dir RBEDirectory, isRoot bool) error
	materializeDir = func(curDir string, dir RBEDirectory, isRoot bool) error {
		if !isRoot {
			if _, err := os.Lstat(filepath.Join(curDir, CacheStampFileName)); err == nil {
				// curDir is a preserved nested child destination; never overwrite its contents.
				return nil
			}
		}
		if fi, err := os.Lstat(curDir); err == nil && (!fi.IsDir() || fi.Mode()&os.ModeSymlink != 0) {
			if err := os.RemoveAll(curDir); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(curDir, 0755); err != nil {
			return err
		}
		for _, f := range dir.Files {
			filePath := filepath.Join(curDir, f.Name)
			if fi, err := os.Lstat(filePath); err == nil && fi.IsDir() && containsNestedCacheStamp(filePath) {
				continue
			}
			if err := os.RemoveAll(filePath); err != nil {
				return err
			}
			mode := os.FileMode(0644)
			if f.IsExecutable {
				mode = 0755
			}
			fd, err := os.OpenFile(filePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
			if err != nil {
				return err
			}
			if err := fd.Close(); err != nil {
				_ = os.Remove(filePath)
				return err
			}
			ari := fmt.Appendf(nil, "rbe:%s:%d:%d", f.Digest.Hash, f.Digest.SizeBytes, f.Digest.SizeBytes)
			if err := setXattr(filePath, CasfsARISizeXattr, ari); err != nil {
				_ = os.Remove(filePath)
				return fmt.Errorf("failed to set %s on %s: %w", CasfsARISizeXattr, filePath, err)
			}
			if err := os.Chmod(filePath, mode); err != nil {
				_ = os.Remove(filePath)
				return err
			}
		}
		for _, sym := range dir.Symlinks {
			symPath := filepath.Join(curDir, sym.Name)
			if fi, err := os.Lstat(symPath); err == nil && fi.IsDir() && containsNestedCacheStamp(symPath) {
				continue
			}
			if err := os.RemoveAll(symPath); err != nil {
				return err
			}
			if err := os.Symlink(sym.Target, symPath); err != nil {
				return err
			}
		}
		for _, sub := range dir.Directories {
			if err := materializeDir(filepath.Join(curDir, sub.Name), sub, false); err != nil {
				return err
			}
		}
		return nil
	}

	return materializeDir(destDir, tree.Root, true)
}

// ABFSMapClient defines the 20-byte SHA-1 Git object and abfs-maps operations
// used to store and resolve (pkgName, instanceID) -> RBETree digest pointers.
type ABFSMapClient interface {
	PutGitObject(ctx context.Context, sha1Hex string, gitObj []byte) error
	GetGitObject(ctx context.Context, sha1Hex string) ([]byte, bool, error)
	AddMapResult(ctx context.Context, fromSHA1Hex, toSHA1Hex string) error
	MapResults(ctx context.Context, fromSHA1Hex string) ([]string, error)
}

// RBEClient defines the hybrid abfs-maps pointer store and REAPI v2 ContentAddressableStorage
// operations used by Jiri's read-through / write-back prebuilt cache.
type RBEClient interface {
	ABFSMapClient
	FindMissingBlobs(ctx context.Context, digests []RBEDigest) ([]RBEDigest, error)
	BatchReadBlobs(ctx context.Context, digests []RBEDigest) (map[RBEDigest][]byte, error)
	BatchUpdateBlobs(ctx context.Context, blobs map[RBEDigest][]byte) error
}

// ResolveTreeDigestViaABFSMaps queries abfs-maps for the Git blob corresponding to
// (pkgName, instanceID) and decodes the target RBETree digest.
func ResolveTreeDigestViaABFSMaps(ctx context.Context, client ABFSMapClient, pkgName, instanceID string) (RBEDigest, bool, error) {
	_, fromHash := SynthesizeABFSMapKey(pkgName, instanceID)
	toHashes, err := client.MapResults(ctx, fromHash)
	if err != nil || len(toHashes) == 0 {
		return RBEDigest{}, false, err
	}
	for _, toHash := range slices.Backward(toHashes) {
		toObj, ok, err := client.GetGitObject(ctx, toHash)
		if err != nil {
			return RBEDigest{}, false, err
		}
		if !ok {
			continue
		}
		treeDigest, err := DecodeRBEResultGitBlob(toObj)
		if err != nil {
			continue
		}
		return treeDigest, true, nil
	}
	return RBEDigest{}, false, nil
}

// RecordTreeDigestViaABFSMaps uploads both the request Git blob ("cipd-rbe-req:v1:...")
// and response Git blob ("cipd-rbe-tree:v1:<sha256>:<size>") and binds them via AddMapResult.
func RecordTreeDigestViaABFSMaps(ctx context.Context, client ABFSMapClient, pkgName, instanceID string, treeDigest RBEDigest) error {
	reqGitObj, fromHash := SynthesizeABFSMapKey(pkgName, instanceID)
	respGitObj, toHash := EncodeRBEResultGitBlob(treeDigest)
	if err := client.PutGitObject(ctx, fromHash, reqGitObj); err != nil {
		return err
	}
	if err := client.PutGitObject(ctx, toHash, respGitObj); err != nil {
		return err
	}
	return client.AddMapResult(ctx, fromHash, toHash)
}

const (
	// rbeBatchMaxSingleBlobBytes is the 2 MB threshold above which blobs are streamed
	// via ByteStream.Write / ByteStream.Read instead of BatchUpdateBlobs / BatchReadBlobs.
	rbeBatchMaxSingleBlobBytes = 2 * 1024 * 1024
	// rbeBatchMaxTotalBytes is the 3 MB maximum combined payload size per batch RPC.
	rbeBatchMaxTotalBytes = 3 * 1024 * 1024
	// rbePerBlobWireOverhead accounts for the ~80 bytes of REAPI v2 protobuf framing per blob
	// (64-byte SHA-256 hex string, varint size, and nested message tags/lengths).
	rbePerBlobWireOverhead = 128
	// rbeBatchMaxCount caps the number of blobs per BatchUpdateBlobs / BatchReadBlobs RPC.
	rbeBatchMaxCount = 1000
	// rbeByteStreamChunkBytes is the 1 MB chunk size per ByteStream.Write frame.
	rbeByteStreamChunkBytes = 1024 * 1024
	// rbeFindMissingBatchCount is the max number of digests per FindMissingBlobs call.
	rbeFindMissingBatchCount = 4000
	// rbeMaxGRPCFrameBytes is the maximum single gRPC message frame size (16 MiB) accepted from RBE.
	rbeMaxGRPCFrameBytes = 16 * 1024 * 1024
	// rbeMaxTransientRetries is the maximum number of per-RPC retries for transient
	// errors (such as gRPC status 14 UNAVAILABLE or HTTP 503).
	rbeMaxTransientRetries = 4
	// rbeDefaultRetryBaseDelay is the initial exponential backoff delay for transient RBE RPC errors.
	rbeDefaultRetryBaseDelay = 200 * time.Millisecond
	// rbeMaxRetryDelay caps the per-attempt exponential backoff delay for transient RBE RPC errors.
	rbeMaxRetryDelay = 2 * time.Second
)

// LiveRBEClientOptions configures a LiveRBEClient backed by local ABFS cacheman
// (for Option 1 abfs-maps pointers) and Google RBE CAS over HTTP/2 gRPC.
type LiveRBEClientOptions struct {
	InstanceName   string
	ServiceAddr    string
	BaseURL        string
	ABFSCacheDir   string
	HTTPClient     *http.Client
	TokenSource    func(ctx context.Context) (string, error)
	RetryBaseDelay time.Duration
}

// LiveRBEClient implements RBEClient against the workstation's local ABFS cacheman
// daemon (<abfsCacheDir>/http.socket, <abfsCacheDir>/socket, <abfsCacheDir>/blobs/)
// and Google RBE CAS / ByteStream over HTTP/2 gRPC.
type LiveRBEClient struct {
	instanceName     string
	baseURL          string
	abfsCacheDir     string
	httpClient       *http.Client
	udsHTTPClient    *http.Client
	tokenSource      func(ctx context.Context) (string, error)
	retryBaseDelay   time.Duration
	findMissingCalls atomic.Int64

	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// NewLiveRBEClient constructs a LiveRBEClient from explicit LiveRBEClientOptions.
func NewLiveRBEClient(opts LiveRBEClientOptions) *LiveRBEClient {
	inst := opts.InstanceName
	svc := opts.ServiceAddr
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" && svc != "" {
		if strings.HasPrefix(svc, "http://") || strings.HasPrefix(svc, "https://") {
			baseURL = strings.TrimRight(svc, "/")
		} else {
			baseURL = "https://" + strings.TrimRight(svc, "/")
		}
	}
	abfsDir := opts.ABFSCacheDir
	hc := opts.HTTPClient
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ForceAttemptHTTP2 = true
		hc = &http.Client{
			Transport: tr,
			Timeout:   10 * time.Minute,
		}
	}
	httpSockPath := filepath.Join(abfsDir, "http.socket")
	udsClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", httpSockPath)
			},
		},
		Timeout: 60 * time.Second,
	}

	retryBaseDelay := opts.RetryBaseDelay
	if retryBaseDelay <= 0 {
		retryBaseDelay = rbeDefaultRetryBaseDelay
	}
	c := &LiveRBEClient{
		instanceName:   inst,
		baseURL:        baseURL,
		abfsCacheDir:   abfsDir,
		httpClient:     hc,
		udsHTTPClient:  udsClient,
		retryBaseDelay: retryBaseDelay,
	}
	if opts.TokenSource != nil {
		c.tokenSource = opts.TokenSource
	} else {
		c.tokenSource = c.defaultTokenSource
	}
	return c
}

// FindMissingCalls returns the number of FindMissingBlobs invocations made against this client.
func (c *LiveRBEClient) FindMissingCalls() int64 {
	return c.findMissingCalls.Load()
}

// InstanceName returns the REAPI v2 instance name configured on this LiveRBEClient.
func (c *LiveRBEClient) InstanceName() string {
	return c.instanceName
}

// BaseURL returns the RBE service base URL configured on this LiveRBEClient.
func (c *LiveRBEClient) BaseURL() string {
	return c.baseURL
}

// CachemanConfig holds the active daemon configuration returned by ABFS cacheman's
// GET /read-config endpoint over <abfsCacheDir>/http.socket.
type CachemanConfig struct {
	RBEInstance string `json:"RBEInstance"`
	RBERemote   string `json:"RBERemote"`
	CacheDir    string `json:"CacheDir"`
}

// ReadCachemanConfig queries GET http://localhost/read-config over <abfsCacheDir>/http.socket
// with a 5-second timeout and decodes the active ABFS cacheman configuration.
func ReadCachemanConfig(ctx context.Context, abfsCacheDir string) (*CachemanConfig, error) {
	if abfsCacheDir == "" {
		return nil, fmt.Errorf("abfsCacheDir is empty")
	}
	httpSockPath := filepath.Join(abfsCacheDir, "http.socket")
	udsClient := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", httpSockPath)
			},
		},
		Timeout: 5 * time.Second,
	}
	defer udsClient.CloseIdleConnections()
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://localhost/read-config", nil)
	if err != nil {
		return nil, err
	}
	resp, err := udsClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cacheman /read-config on %s failed: %w", httpSockPath, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("failed to read cacheman /read-config response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cacheman /read-config status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var cfg CachemanConfig
	if err := json.Unmarshal(body, &cfg); err != nil {
		return nil, fmt.Errorf("failed to decode cacheman /read-config JSON: %w", err)
	}
	return &cfg, nil
}

// NewRBEClientForCheckout returns a LiveRBEClient configured from checkout.
// It requires ABFSCacheDir to be configured via 'jiri init', and auto-discovers
// RBEInstance and RBEService from cacheman's /read-config endpoint on
// <abfsCacheDir>/http.socket whenever they are not explicitly overridden in .jiri_root/config.
func NewRBEClientForCheckout(checkout *jiri.Checkout) (RBEClient, error) {
	if checkout == nil || checkout.ABFSCacheDir == "" {
		return nil, fmt.Errorf("RBE prebuilt provider requires -abfs-cache-dir to be configured via 'jiri init'")
	}
	rbeInstance := strings.TrimSpace(checkout.RBEInstance)
	rbeService := strings.TrimSpace(checkout.RBEService)
	if rbeInstance == "" || rbeService == "" {
		cmCfg, err := ReadCachemanConfig(context.Background(), checkout.ABFSCacheDir)
		if err != nil {
			return nil, fmt.Errorf("failed to auto-discover RBE configuration from cacheman (%w); ensure RBEInstance and RBERemote are configured in your ABFS instance ('abfs init --rbe-instance=... --rbe-remote=...') or pass 'jiri init -rbe-instance=... -rbe-service=...'", err)
		}
		if rbeInstance == "" {
			rbeInstance = strings.TrimSpace(cmCfg.RBEInstance)
		}
		if rbeService == "" {
			rbeService = strings.TrimSpace(cmCfg.RBERemote)
		}
	}
	if rbeInstance == "" || rbeService == "" {
		return nil, fmt.Errorf("cacheman /read-config returned empty RBEInstance (%q) or RBERemote (%q); configure them in your ABFS instance ('abfs init --rbe-instance=... --rbe-remote=...') or pass 'jiri init -rbe-instance=... -rbe-service=...'", rbeInstance, rbeService)
	}
	return NewLiveRBEClient(LiveRBEClientOptions{
		InstanceName: rbeInstance,
		ServiceAddr:  rbeService,
		ABFSCacheDir: checkout.ABFSCacheDir,
	}), nil
}

func (c *LiveRBEClient) abfsBlobPath(sha1Hex string) string {
	return filepath.Join(c.abfsCacheDir, "blobs", sha1Hex[:3], sha1Hex[3:])
}

// ABFSCacheDir returns the local ABFS cache directory configured on this LiveRBEClient.
func (c *LiveRBEClient) ABFSCacheDir() string {
	return c.abfsCacheDir
}

// PutGitObject verifies the 20-byte SHA-1 of gitObj, strips the "blob <len>\x00" header,
// writes the raw payload atomically into <abfsCacheDir>/blobs/<sha1[:3]>/<sha1[3:]>,
// and sends a 21-byte NewBlobType (0x07 + 20-byte SHA-1) notification to <abfsCacheDir>/socket.
func (c *LiveRBEClient) PutGitObject(ctx context.Context, sha1Hex string, gitObj []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sha1Hex = strings.ToLower(strings.TrimSpace(sha1Hex))
	if len(sha1Hex) != 40 {
		return fmt.Errorf("PutGitObject invalid SHA-1 hex %q", sha1Hex)
	}
	rawHash, err := hex.DecodeString(sha1Hex)
	if err != nil {
		return err
	}
	sum := sha1.Sum(gitObj)
	if got := hex.EncodeToString(sum[:]); got != sha1Hex {
		return fmt.Errorf("PutGitObject SHA-1 mismatch: declared %s, actual %s", sha1Hex, got)
	}

	payload := gitObj
	if bytes.HasPrefix(gitObj, []byte("blob ")) {
		if _, body, ok := bytes.Cut(gitObj, []byte{0}); ok {
			payload = body
		}
	}

	blobPath := c.abfsBlobPath(sha1Hex)
	blobDir := filepath.Dir(blobPath)
	if err := os.MkdirAll(blobDir, 0755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(blobDir, ".tmp-blob-*")
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, blobPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	// Notify cacheman's binary socket so DAGSync queues the blob for upload.
	binSock := filepath.Join(c.abfsCacheDir, "socket")
	var d net.Dialer
	d.Timeout = 5 * time.Second
	conn, dialErr := d.DialContext(ctx, "unix", binSock)
	if dialErr != nil {
		return fmt.Errorf("failed to connect to cacheman binary socket %s: %w", binSock, dialErr)
	}
	deadline := time.Now().Add(10 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetWriteDeadline(deadline)
	var msg [21]byte
	msg[0] = 0x07 // NewBlobType
	copy(msg[1:], rawHash)
	_, writeErr := conn.Write(msg[:])
	closeErr := conn.Close()
	if writeErr != nil {
		return fmt.Errorf("cacheman NewBlob write failed: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("cacheman NewBlob close failed: %w", closeErr)
	}
	return nil
}

func verifyGitBlobPayloadSHA1(data []byte, wantSHA1Hex string) bool {
	framed := data
	if !bytes.HasPrefix(data, []byte("blob ")) || !bytes.Contains(data, []byte{0}) {
		framed = encodeGitBlob(data)
	}
	sum := sha1.Sum(framed)
	return hex.EncodeToString(sum[:]) == wantSHA1Hex
}

// GetGitObject checks <abfsCacheDir>/blobs/<sha1[:3]>/<sha1[3:]> on disk first, and on miss
// sends a 25-byte FetchBlobType (0x01) request over <abfsCacheDir>/socket so cacheman fetches
// the blob from abfs-server into the local blob cache.
func (c *LiveRBEClient) GetGitObject(ctx context.Context, sha1Hex string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	sha1Hex = strings.ToLower(strings.TrimSpace(sha1Hex))
	if len(sha1Hex) != 40 {
		return nil, false, fmt.Errorf("GetGitObject invalid SHA-1 hex %q", sha1Hex)
	}
	rawHash, err := hex.DecodeString(sha1Hex)
	if err != nil {
		return nil, false, err
	}
	blobPath := c.abfsBlobPath(sha1Hex)
	if data, err := os.ReadFile(blobPath); err == nil {
		if verifyGitBlobPayloadSHA1(data, sha1Hex) {
			return data, true, nil
		}
		_ = os.Remove(blobPath)
	}

	binSock := filepath.Join(c.abfsCacheDir, "socket")
	var d net.Dialer
	d.Timeout = 10 * time.Second
	conn, err := d.DialContext(ctx, "unix", binSock)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to connect to cacheman binary socket %s: %w", binSock, err)
	}
	defer conn.Close()
	deadline := time.Now().Add(30 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	var req [25]byte
	req[0] = 0x01 // FetchBlobType
	binary.LittleEndian.PutUint32(req[1:5], 1)
	copy(req[5:25], rawHash)
	if _, err := conn.Write(req[:]); err != nil {
		return nil, false, fmt.Errorf("cacheman FetchBlob write failed: %w", err)
	}

	var resp [6]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return nil, false, fmt.Errorf("cacheman FetchBlob read failed: %w", err)
	}
	if resp[0] != 0x02 { // FetchBlobResponseType
		return nil, false, fmt.Errorf("unexpected cacheman response type 0x%02x (want 0x02)", resp[0])
	}
	if count := binary.LittleEndian.Uint32(resp[1:5]); count != 1 {
		return nil, false, fmt.Errorf("unexpected cacheman FetchBlob response count %d (want 1)", count)
	}
	switch resp[5] {
	case 0x01: // ResultSuccess
		data, err := os.ReadFile(blobPath)
		if err != nil {
			return nil, false, err
		}
		if !verifyGitBlobPayloadSHA1(data, sha1Hex) {
			_ = os.Remove(blobPath)
			return nil, false, fmt.Errorf("corrupted git blob at %s after FetchBlob: SHA-1 mismatch for %s", blobPath, sha1Hex)
		}
		return data, true, nil
	case 0x02: // ResultNotFound
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("cacheman FetchBlob(%s) returned status 0x%02x", sha1Hex, resp[5])
	}
}

// AddMapResult registers a (fromSHA1Hex -> toSHA1Hex) mapping via cacheman's /new-map
// endpoint and flushes pending DAGSync uploads via /sync/wait.
func (c *LiveRBEClient) AddMapResult(ctx context.Context, fromSHA1Hex, toSHA1Hex string) error {
	payload, err := json.Marshal(struct {
		From      string `json:"From"`
		To        string `json:"To"`
		LocalOnly bool   `json:"LocalOnly"`
	}{
		From:      fromSHA1Hex,
		To:        toSHA1Hex,
		LocalOnly: false,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/new-map", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.udsHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("cacheman /new-map failed: %w", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cacheman /new-map status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	syncReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/sync/wait?timeout=30", nil)
	if err != nil {
		return err
	}
	syncResp, err := c.udsHTTPClient.Do(syncReq)
	if err != nil {
		return fmt.Errorf("cacheman /sync/wait failed: %w", err)
	}
	syncBody, _ := io.ReadAll(syncResp.Body)
	_ = syncResp.Body.Close()
	if syncResp.StatusCode < 200 || syncResp.StatusCode >= 300 {
		return fmt.Errorf("cacheman /sync/wait status %d: %s", syncResp.StatusCode, strings.TrimSpace(string(syncBody)))
	}
	return nil
}

// MapResults queries cacheman's local /map-results first, and if empty invokes /fetch-map
// to pull the mapping from abfs-server before querying /map-results again.
func (c *LiveRBEClient) MapResults(ctx context.Context, fromSHA1Hex string) ([]string, error) {
	res, err := c.queryCachemanMapResults(ctx, fromSHA1Hex)
	if err != nil || len(res) > 0 {
		return res, err
	}

	bodyBytes, err := json.Marshal(fromSHA1Hex)
	if err != nil {
		return nil, err
	}
	fetchReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/fetch-map", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	fetchReq.Header.Set("Content-Type", "application/json")
	fetchResp, err := c.udsHTTPClient.Do(fetchReq)
	if err != nil {
		return nil, fmt.Errorf("cacheman /fetch-map failed: %w", err)
	}
	fetchBody, _ := io.ReadAll(fetchResp.Body)
	_ = fetchResp.Body.Close()
	if fetchResp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if fetchResp.StatusCode < 200 || fetchResp.StatusCode >= 300 {
		return nil, fmt.Errorf("cacheman /fetch-map status %d: %s", fetchResp.StatusCode, strings.TrimSpace(string(fetchBody)))
	}

	return c.queryCachemanMapResults(ctx, fromSHA1Hex)
}

func (c *LiveRBEClient) queryCachemanMapResults(ctx context.Context, fromSHA1Hex string) ([]string, error) {
	bodyBytes, err := json.Marshal(fromSHA1Hex)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/map-results", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.udsHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cacheman /map-results failed: %w", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cacheman /map-results status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var results []string
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &results); err != nil {
		return nil, fmt.Errorf("cacheman /map-results decode failed: %w", err)
	}
	return results, nil
}

type grpcStatusError struct {
	code    string
	message string
}

func (e *grpcStatusError) Error() string {
	return fmt.Sprintf("gRPC status %s: %s", e.code, e.message)
}

type rbeHTTPStatusError struct {
	rpcPath    string
	statusCode int
	body       string
}

func (e *rbeHTTPStatusError) Error() string {
	return fmt.Sprintf("RBE gRPC %s HTTP %d: %s", e.rpcPath, e.statusCode, e.body)
}

func isUnauthenticatedRBEError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *grpcStatusError
	if errors.As(err, &statusErr) && statusErr.code == "16" {
		return true
	}
	var httpErr *rbeHTTPStatusError
	if errors.As(err, &httpErr) && httpErr.statusCode == http.StatusUnauthorized {
		return true
	}
	return false
}

func isTransientRBEError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *grpcStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.code {
		case "4", "8", "10", "14": // DEADLINE_EXCEEDED, RESOURCE_EXHAUSTED, ABORTED, UNAVAILABLE
			return true
		}
	}
	var httpErr *rbeHTTPStatusError
	if errors.As(err, &httpErr) {
		switch httpErr.statusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	return false
}

var (
	googleOAuthTokenURLMu sync.Mutex
	googleOAuthTokenURL   = "https://oauth2.googleapis.com/token"
	gceMetadataTokenURLMu sync.Mutex
	gceMetadataTokenURL   = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	credHelperTimeoutMu   sync.Mutex
	credHelperTimeout     = 15 * time.Second
)

// SetGoogleOAuthTokenURLForTest overrides the OAuth2 token endpoint used by defaultTokenSource.
func SetGoogleOAuthTokenURLForTest(tokenURL string) (restore func()) {
	googleOAuthTokenURLMu.Lock()
	prev := googleOAuthTokenURL
	googleOAuthTokenURL = tokenURL
	googleOAuthTokenURLMu.Unlock()
	return func() {
		googleOAuthTokenURLMu.Lock()
		googleOAuthTokenURL = prev
		googleOAuthTokenURLMu.Unlock()
	}
}

// SetGCEMetadataTokenURLForTest overrides the GCE metadata token endpoint used by defaultTokenSource.
func SetGCEMetadataTokenURLForTest(tokenURL string) (restore func()) {
	gceMetadataTokenURLMu.Lock()
	prev := gceMetadataTokenURL
	gceMetadataTokenURL = tokenURL
	gceMetadataTokenURLMu.Unlock()
	return func() {
		gceMetadataTokenURLMu.Lock()
		gceMetadataTokenURL = prev
		gceMetadataTokenURLMu.Unlock()
	}
}

// SetCredHelperTimeoutForTest overrides the credential helper subprocess timeout used by defaultTokenSource.
func SetCredHelperTimeoutForTest(timeout time.Duration) (restore func()) {
	credHelperTimeoutMu.Lock()
	prev := credHelperTimeout
	credHelperTimeout = timeout
	credHelperTimeoutMu.Unlock()
	return func() {
		credHelperTimeoutMu.Lock()
		credHelperTimeout = prev
		credHelperTimeoutMu.Unlock()
	}
}

const (
	luciAuthCredentialHelperEnv = "LUCI_AUTH_CREDENTIAL_HELPER"
	rbeOAuthScope               = "https://www.googleapis.com/auth/cloud-platform"
)

func parseCredentialHelperExpiry(raw string) (time.Time, error) {
	if t, err := time.Parse(time.UnixDate, raw); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid expiry %q (expected UnixDate or RFC3339)", raw)
}

func fetchTokenFromCredentialHelper(ctx context.Context, helper string) (string, time.Time, error) {
	credHelperTimeoutMu.Lock()
	timeout := credHelperTimeout
	credHelperTimeoutMu.Unlock()

	helperCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(helperCtx, helper, "-scopes", rbeOAuthScope)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 200 * time.Millisecond

	if err := cmd.Run(); err != nil {
		if helperCtx.Err() != nil {
			err = helperCtx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", time.Time{}, fmt.Errorf("credential helper %q failed: %w: %s", helper, err, msg)
		}
		return "", time.Time{}, fmt.Errorf("credential helper %q failed: %w", helper, err)
	}

	var out struct {
		Token   string            `json:"token"`
		Headers map[string]string `json:"headers"`
		Expiry  string            `json:"expiry"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return "", time.Time{}, fmt.Errorf("credential helper %q returned invalid JSON: %w", helper, err)
	}
	token := strings.TrimSpace(out.Token)
	if token == "" {
		return "", time.Time{}, fmt.Errorf("credential helper %q returned empty token", helper)
	}
	if len(out.Headers) > 0 {
		if auth, ok := out.Headers["Authorization"]; ok && auth != "" && auth != "Bearer "+token {
			return "", time.Time{}, fmt.Errorf("credential helper %q returned mismatched Authorization header", helper)
		}
	}

	now := time.Now()
	rawExpiry := strings.TrimSpace(out.Expiry)
	var tokenExpiry time.Time
	if rawExpiry == "" {
		tokenExpiry = now.Add(4 * time.Minute)
	} else {
		parsedExpiry, err := parseCredentialHelperExpiry(rawExpiry)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("credential helper %q returned %w", helper, err)
		}
		if !parsedExpiry.After(now) {
			return "", time.Time{}, fmt.Errorf("credential helper %q returned expired token (expired at %s)", helper, parsedExpiry.UTC().Format(time.RFC3339))
		}
		if parsedExpiry.Sub(now) > 5*time.Minute {
			tokenExpiry = parsedExpiry.Add(-5 * time.Minute)
		} else {
			tokenExpiry = parsedExpiry
		}
	}
	return token, tokenExpiry, nil
}

func (c *LiveRBEClient) invalidateCachedToken(failedToken string) {
	c.tokenMu.Lock()
	if failedToken == "" || c.cachedToken == failedToken {
		c.cachedToken = ""
		c.tokenExpiry = time.Time{}
	}
	c.tokenMu.Unlock()
}

func (c *LiveRBEClient) defaultTokenSource(ctx context.Context) (string, error) {
	if strings.HasPrefix(c.baseURL, "http://127.0.0.1:") || strings.HasPrefix(c.baseURL, "http://localhost:") || strings.HasPrefix(c.baseURL, "http://[::1]:") {
		return "", nil
	}
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.cachedToken != "" && time.Now().Add(60*time.Second).Before(c.tokenExpiry) {
		return c.cachedToken, nil
	}

	// 1. Check Application Default Credentials JSON file ($GOOGLE_APPLICATION_CREDENTIALS or ~/.config/gcloud/application_default_credentials.json).
	adcPath := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	if adcPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			adcPath = filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
		}
	}
	if adcPath != "" {
		if adcBytes, err := os.ReadFile(adcPath); err == nil {
			var cred struct {
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
				RefreshToken string `json:"refresh_token"`
				Type         string `json:"type"`
			}
			if json.Unmarshal(adcBytes, &cred) == nil && cred.Type == "authorized_user" && cred.RefreshToken != "" {
				form := url.Values{
					"client_id":     {cred.ClientID},
					"client_secret": {cred.ClientSecret},
					"refresh_token": {cred.RefreshToken},
					"grant_type":    {"refresh_token"},
				}
				googleOAuthTokenURLMu.Lock()
				tokenURL := googleOAuthTokenURL
				googleOAuthTokenURLMu.Unlock()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
				if err == nil {
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					hc := &http.Client{Timeout: 15 * time.Second}
					if resp, err := hc.Do(req); err == nil {
						body, _ := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if resp.StatusCode == http.StatusOK {
							var tok struct {
								AccessToken string `json:"access_token"`
								ExpiresIn   int64  `json:"expires_in"`
							}
							if json.Unmarshal(body, &tok) == nil && tok.AccessToken != "" {
								c.cachedToken = tok.AccessToken
								if exp := tok.ExpiresIn - 300; exp > 0 {
									c.tokenExpiry = time.Now().Add(time.Duration(exp) * time.Second)
								} else if tok.ExpiresIn > 0 {
									c.tokenExpiry = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
								} else {
									c.tokenExpiry = time.Now().Add(4 * time.Minute)
								}
								return c.cachedToken, nil
							}
						}
					}
				}
			}
		}
	}

	// 2. Check LUCI/Reclient credential helper ($LUCI_AUTH_CREDENTIAL_HELPER) before
	// the GCE metadata server so environments configured with a credential helper do not
	// fall back to an unprivileged VM default service account.
	var credHelperErr error
	if helper := strings.TrimSpace(os.Getenv(luciAuthCredentialHelperEnv)); helper != "" {
		if tok, exp, err := fetchTokenFromCredentialHelper(ctx, helper); err == nil {
			c.cachedToken = tok
			c.tokenExpiry = exp
			return c.cachedToken, nil
		} else {
			credHelperErr = err
		}
	}

	// 3. Fallback to GCE metadata server.
	gceMetadataTokenURLMu.Lock()
	metaURL := gceMetadataTokenURL
	gceMetadataTokenURLMu.Unlock()
	metaReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err == nil {
		metaReq.Header.Set("Metadata-Flavor", "Google")
		hc := &http.Client{Timeout: 3 * time.Second}
		if resp, err := hc.Do(metaReq); err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var tok struct {
					AccessToken string `json:"access_token"`
					ExpiresIn   int64  `json:"expires_in"`
				}
				if json.Unmarshal(body, &tok) == nil && tok.AccessToken != "" {
					c.cachedToken = tok.AccessToken
					if exp := tok.ExpiresIn - 300; exp > 0 {
						c.tokenExpiry = time.Now().Add(time.Duration(exp) * time.Second)
					} else if tok.ExpiresIn > 0 {
						c.tokenExpiry = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
					}
					return c.cachedToken, nil
				}
			}
		}
	}

	// 4. Fallback to gcloud CLI with a bounded subprocess timeout.
	gcloudCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(gcloudCtx, "gcloud", "auth", "application-default", "print-access-token").Output()
	if err != nil {
		if credHelperErr != nil {
			return "", fmt.Errorf("failed to obtain OAuth2 token from ADC, %s (%v), metadata server, or gcloud: %w", luciAuthCredentialHelperEnv, credHelperErr, err)
		}
		return "", fmt.Errorf("failed to obtain OAuth2 token from ADC, metadata server, or gcloud: %w", err)
	}
	c.cachedToken = strings.TrimSpace(string(out))
	c.tokenExpiry = time.Now().Add(4 * time.Minute)
	return c.cachedToken, nil
}

func frameGRPCMessage(msg []byte) []byte {
	out := make([]byte, 5+len(msg))
	out[0] = 0
	binary.BigEndian.PutUint32(out[1:5], uint32(len(msg)))
	copy(out[5:], msg)
	return out
}

func (c *LiveRBEClient) invokeGRPCStream(ctx context.Context, rpcPath string, framedReqBody []byte) ([][]byte, error) {
	var frames [][]byte
	err := c.invokeGRPCStreamWithHandler(ctx, rpcPath, framedReqBody, func() {
		frames = nil
	}, func(frame []byte) error {
		frames = append(frames, frame)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return frames, nil
}

func (c *LiveRBEClient) retryRBERPC(ctx context.Context, fn func() error) error {
	authRetried := false
	transientRetries := 0
	delay := c.retryBaseDelay
	if delay <= 0 {
		delay = rbeDefaultRetryBaseDelay
	}
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if isUnauthenticatedRBEError(err) && !authRetried {
			authRetried = true
			continue
		}
		if isTransientRBEError(err) && transientRetries < rbeMaxTransientRetries {
			transientRetries++
			sleepDelay := min(delay, rbeMaxRetryDelay)
			var jitterByte [1]byte
			if _, rErr := rand.Read(jitterByte[:]); rErr == nil {
				sleepDelay += time.Duration(int64(sleepDelay) * int64(jitterByte[0]) / 1024)
			}
			timer := time.NewTimer(sleepDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			delay = min(delay*2, rbeMaxRetryDelay)
			continue
		}
		return err
	}
}

func (c *LiveRBEClient) invokeGRPCStreamWithHandler(ctx context.Context, rpcPath string, framedReqBody []byte, onStart func(), onFrame func(frame []byte) error) error {
	return c.retryRBERPC(ctx, func() error {
		if onStart != nil {
			onStart()
		}
		return c.invokeGRPCStreamReaderWithHandler(ctx, rpcPath, bytes.NewReader(framedReqBody), onFrame)
	})
}

func (c *LiveRBEClient) invokeGRPCStreamReader(ctx context.Context, rpcPath string, reqBody io.Reader) ([][]byte, error) {
	var frames [][]byte
	err := c.invokeGRPCStreamReaderWithHandler(ctx, rpcPath, reqBody, func(frame []byte) error {
		frames = append(frames, frame)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return frames, nil
}

func (c *LiveRBEClient) invokeGRPCStreamReaderWithHandler(ctx context.Context, rpcPath string, reqBody io.Reader, onFrame func(frame []byte) error) error {
	token, err := c.tokenSource(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+rpcPath, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("RBE gRPC %s failed: %w", rpcPath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			c.invalidateCachedToken(token)
		}
		errBody, _ := io.ReadAll(resp.Body)
		return &rbeHTTPStatusError{
			rpcPath:    rpcPath,
			statusCode: resp.StatusCode,
			body:       strings.TrimSpace(string(errBody)),
		}
	}

	for {
		var hdr [5]byte
		_, err := io.ReadFull(resp.Body, hdr[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("RBE gRPC %s frame header read error: %w", rpcPath, err)
		}
		if hdr[0] != 0 {
			return fmt.Errorf("RBE gRPC %s compressed frame flag %d not supported", rpcPath, hdr[0])
		}
		length := binary.BigEndian.Uint32(hdr[1:5])
		if length > rbeMaxGRPCFrameBytes {
			return fmt.Errorf("RBE gRPC %s frame size %d exceeds maximum %d", rpcPath, length, rbeMaxGRPCFrameBytes)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(resp.Body, payload); err != nil {
			return fmt.Errorf("RBE gRPC %s frame body read error: %w", rpcPath, err)
		}
		if err := onFrame(payload); err != nil {
			return err
		}
	}

	grpcStatus := resp.Trailer.Get("Grpc-Status")
	if grpcStatus == "" {
		grpcStatus = resp.Header.Get("Grpc-Status")
	}
	if grpcStatus == "" {
		return fmt.Errorf("RBE gRPC %s missing Grpc-Status header/trailer", rpcPath)
	}
	if grpcStatus != "0" {
		if grpcStatus == "16" {
			c.invalidateCachedToken(token)
		}
		grpcMsg := resp.Trailer.Get("Grpc-Message")
		if grpcMsg == "" {
			grpcMsg = resp.Header.Get("Grpc-Message")
		}
		return &grpcStatusError{code: grpcStatus, message: grpcMsg}
	}
	return nil
}

func (c *LiveRBEClient) invokeGRPCUnary(ctx context.Context, rpcPath string, reqMsg []byte) ([]byte, error) {
	frames, err := c.invokeGRPCStream(ctx, rpcPath, frameGRPCMessage(reqMsg))
	if err != nil {
		return nil, err
	}
	if len(frames) != 1 {
		return nil, fmt.Errorf("RBE gRPC unary %s returned %d frames, want 1", rpcPath, len(frames))
	}
	return frames[0], nil
}

// FindMissingBlobs queries REAPI v2 ContentAddressableStorage.FindMissingBlobs in batches of up to 4,000 digests.
func (c *LiveRBEClient) FindMissingBlobs(ctx context.Context, digests []RBEDigest) ([]RBEDigest, error) {
	c.findMissingCalls.Add(1)
	seen := make(map[RBEDigest]bool, len(digests))
	var filtered []RBEDigest
	for _, d := range digests {
		if err := d.Validate(); err != nil {
			return nil, err
		}
		if d.SizeBytes == 0 && d.Hash == EmptyDirectoryDigest.Hash {
			continue
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		filtered = append(filtered, d)
	}
	if len(filtered) == 0 {
		return nil, nil
	}

	var allMissing []RBEDigest
	for start := 0; start < len(filtered); start += rbeFindMissingBatchCount {
		end := min(start+rbeFindMissingBatchCount, len(filtered))
		reqBytes := MarshalFindMissingBlobsRequest(c.instanceName, filtered[start:end])
		respBytes, err := c.invokeGRPCUnary(ctx, "/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs", reqBytes)
		if err != nil {
			return nil, err
		}
		missing, err := UnmarshalFindMissingBlobsResponse(respBytes)
		if err != nil {
			return nil, err
		}
		allMissing = append(allMissing, missing...)
	}
	return allMissing, nil
}

// BatchUpdateBlobs uploads blobs <= 2 MB via ContentAddressableStorage.BatchUpdateBlobs (batched up to 3 MB)
// and streams blobs > 2 MB via ByteStream.Write.
func (c *LiveRBEClient) BatchUpdateBlobs(ctx context.Context, blobs map[RBEDigest][]byte) error {
	if len(blobs) == 0 {
		return nil
	}
	keys := make([]RBEDigest, 0, len(blobs))
	for d, data := range blobs {
		if err := d.Validate(); err != nil {
			return err
		}
		if got := DigestBytes(data); got != d {
			return fmt.Errorf("BatchUpdateBlobs digest mismatch: declared %s, actual %s", d, got)
		}
		keys = append(keys, d)
	}
	slices.SortFunc(keys, compareDigests)

	batchMap := make(map[RBEDigest][]byte)
	var batchBytes int64
	flushBatch := func() error {
		if len(batchMap) == 0 {
			return nil
		}
		reqBytes := MarshalBatchUpdateBlobsRequest(c.instanceName, batchMap)
		respBytes, err := c.invokeGRPCUnary(ctx, "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs", reqBytes)
		if err != nil {
			return err
		}
		if err := verifyBatchUpdateBlobsResponseDigests(respBytes, batchMap); err != nil {
			return err
		}
		batchMap = make(map[RBEDigest][]byte)
		batchBytes = 0
		return nil
	}

	for _, d := range keys {
		data := blobs[d]
		if len(data) > rbeBatchMaxSingleBlobBytes {
			if err := c.byteStreamWrite(ctx, d, data); err != nil {
				return err
			}
			continue
		}
		entryCost := int64(len(data)) + rbePerBlobWireOverhead
		if (batchBytes+entryCost > rbeBatchMaxTotalBytes || len(batchMap) >= rbeBatchMaxCount) && len(batchMap) > 0 {
			if err := flushBatch(); err != nil {
				return err
			}
		}
		batchMap[d] = data
		batchBytes += entryCost
	}
	return flushBatch()
}

func newRandomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (c *LiveRBEClient) byteStreamWrite(ctx context.Context, d RBEDigest, data []byte) error {
	return c.retryRBERPC(ctx, func() error {
		return c.byteStreamWriteOnce(ctx, d, data)
	})
}

func (c *LiveRBEClient) byteStreamWriteOnce(ctx context.Context, d RBEDigest, data []byte) error {
	resName := fmt.Sprintf("%s/uploads/%s/blobs/%s/%d", c.instanceName, newRandomUUID(), d.Hash, d.SizeBytes)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	defer func() {
		_ = pr.Close()
		<-done
	}()
	go func() {
		defer close(done)
		if len(data) == 0 {
			msg := MarshalByteStreamWriteRequest(resName, 0, true, nil)
			if _, err := pw.Write(frameGRPCMessage(msg)); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			_ = pw.Close()
			return
		}
		for offset := 0; offset < len(data); offset += rbeByteStreamChunkBytes {
			end := min(offset+rbeByteStreamChunkBytes, len(data))
			finish := end == len(data)
			rn := ""
			if offset == 0 {
				rn = resName
			}
			msg := MarshalByteStreamWriteRequest(rn, int64(offset), finish, data[offset:end])
			if _, err := pw.Write(frameGRPCMessage(msg)); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		_ = pw.Close()
	}()
	frames, err := c.invokeGRPCStreamReader(ctx, "/google.bytestream.ByteStream/Write", pr)
	if err != nil {
		return err
	}
	return verifyByteStreamWriteResponse(frames, d.SizeBytes)
}

func (c *LiveRBEClient) byteStreamWriteFile(ctx context.Context, d RBEDigest, filePath string) error {
	return c.retryRBERPC(ctx, func() error {
		return c.byteStreamWriteFileOnce(ctx, d, filePath)
	})
}

func (c *LiveRBEClient) byteStreamWriteFileOnce(ctx context.Context, d RBEDigest, filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	resName := fmt.Sprintf("%s/uploads/%s/blobs/%s/%d", c.instanceName, newRandomUUID(), d.Hash, d.SizeBytes)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	defer func() {
		_ = pr.Close()
		<-done
	}()
	go func() {
		defer close(done)
		if d.SizeBytes == 0 {
			msg := MarshalByteStreamWriteRequest(resName, 0, true, nil)
			if _, wErr := pw.Write(frameGRPCMessage(msg)); wErr != nil {
				_ = pw.CloseWithError(wErr)
				return
			}
			_ = pw.Close()
			return
		}
		buf := make([]byte, rbeByteStreamChunkBytes)
		var offset int64
		for offset < d.SizeBytes {
			toRead := min(int64(len(buf)), d.SizeBytes-offset)
			n, rErr := io.ReadFull(f, buf[:toRead])
			if rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF {
				_ = pw.CloseWithError(rErr)
				return
			}
			if n == 0 {
				_ = pw.CloseWithError(fmt.Errorf("unexpected EOF streaming %s at offset %d/%d", filePath, offset, d.SizeBytes))
				return
			}
			finish := offset+int64(n) == d.SizeBytes
			rn := ""
			if offset == 0 {
				rn = resName
			}
			msg := MarshalByteStreamWriteRequest(rn, offset, finish, buf[:n])
			if _, wErr := pw.Write(frameGRPCMessage(msg)); wErr != nil {
				_ = pw.CloseWithError(wErr)
				return
			}
			offset += int64(n)
		}
		_ = pw.Close()
	}()
	frames, err := c.invokeGRPCStreamReader(ctx, "/google.bytestream.ByteStream/Write", pr)
	if err != nil {
		return err
	}
	return verifyByteStreamWriteResponse(frames, d.SizeBytes)
}

// BatchReadBlobs reads blobs <= 2 MB via ContentAddressableStorage.BatchReadBlobs (batched up to 3 MB)
// and streams blobs > 2 MB via ByteStream.Read.
func (c *LiveRBEClient) BatchReadBlobs(ctx context.Context, digests []RBEDigest) (map[RBEDigest][]byte, error) {
	out := make(map[RBEDigest][]byte, len(digests))
	seen := make(map[RBEDigest]bool, len(digests))
	var smallDigests []RBEDigest
	for _, d := range digests {
		if err := d.Validate(); err != nil {
			return nil, err
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		if d.SizeBytes == 0 && d.Hash == EmptyDirectoryDigest.Hash {
			out[d] = nil
			continue
		}
		if d.SizeBytes > rbeBatchMaxSingleBlobBytes {
			data, err := c.byteStreamRead(ctx, d)
			if err != nil {
				return nil, err
			}
			out[d] = data
			continue
		}
		smallDigests = append(smallDigests, d)
	}

	var curBatch []RBEDigest
	var curBytes int64
	flushSmall := func() error {
		if len(curBatch) == 0 {
			return nil
		}
		reqBytes := MarshalBatchReadBlobsRequest(c.instanceName, curBatch)
		respBytes, err := c.invokeGRPCUnary(ctx, "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs", reqBytes)
		if err != nil {
			return err
		}
		readMap, err := UnmarshalBatchReadBlobsResponse(respBytes)
		if err != nil {
			return err
		}
		for _, wantD := range curBatch {
			data, ok := readMap[wantD]
			if !ok {
				return fmt.Errorf("BatchReadBlobs response missing blob %s", wantD)
			}
			if got := DigestBytes(data); got != wantD {
				return fmt.Errorf("BatchReadBlobs digest mismatch for %s: got %s", wantD, got)
			}
			out[wantD] = data
		}
		curBatch = nil
		curBytes = 0
		return nil
	}

	for _, d := range smallDigests {
		entryCost := d.SizeBytes + rbePerBlobWireOverhead
		if (curBytes+entryCost > rbeBatchMaxTotalBytes || len(curBatch) >= rbeBatchMaxCount) && len(curBatch) > 0 {
			if err := flushSmall(); err != nil {
				return nil, err
			}
		}
		curBatch = append(curBatch, d)
		curBytes += entryCost
	}
	if err := flushSmall(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *LiveRBEClient) byteStreamRead(ctx context.Context, d RBEDigest) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	resName := fmt.Sprintf("%s/blobs/%s/%d", c.instanceName, d.Hash, d.SizeBytes)
	reqMsg := MarshalByteStreamReadRequest(resName)
	var buf bytes.Buffer
	err := c.invokeGRPCStreamWithHandler(ctx, "/google.bytestream.ByteStream/Read", frameGRPCMessage(reqMsg), func() {
		buf.Reset()
		if d.SizeBytes > 0 {
			buf.Grow(int(d.SizeBytes))
		}
	}, func(frame []byte) error {
		chunk, err := UnmarshalByteStreamReadResponse(frame)
		if err != nil {
			return err
		}
		if int64(buf.Len())+int64(len(chunk)) > d.SizeBytes {
			return fmt.Errorf("ByteStream.Read for %s exceeded declared size %d bytes (got at least %d bytes)", d, d.SizeBytes, int64(buf.Len())+int64(len(chunk)))
		}
		_, _ = buf.Write(chunk)
		return nil
	})
	if err != nil {
		return nil, err
	}
	data := buf.Bytes()
	if got := DigestBytes(data); got != d {
		return nil, fmt.Errorf("ByteStream.Read digest mismatch for %s: got %s", d, got)
	}
	return data, nil
}

// REAPI v2 & ByteStream protobuf wire helpers.

// MarshalFindMissingBlobsRequest encodes FindMissingBlobsRequest (1: instance_name, 2: repeated Digest).
func MarshalFindMissingBlobsRequest(instanceName string, digests []RBEDigest) []byte {
	var b []byte
	b = appendProtoString(b, 1, instanceName)
	for _, d := range digests {
		b = appendProtoBytes(b, 2, d.MarshalProto())
	}
	return b
}

// UnmarshalFindMissingBlobsRequest decodes the Digest list from FindMissingBlobsRequest.
func UnmarshalFindMissingBlobsRequest(data []byte) ([]RBEDigest, error) {
	var digests []RBEDigest
	err := walkProtoFields(data, func(fieldNum int, wireType int, _ uint64, raw []byte) error {
		if fieldNum == 2 && wireType == 2 {
			d, err := UnmarshalRBEDigest(raw)
			if err != nil {
				return err
			}
			digests = append(digests, d)
		}
		return nil
	})
	return digests, err
}

// MarshalFindMissingBlobsResponse encodes FindMissingBlobsResponse (2: repeated Digest missing_blob_digests).
func MarshalFindMissingBlobsResponse(missing []RBEDigest) []byte {
	var b []byte
	for _, d := range missing {
		b = appendProtoBytes(b, 2, d.MarshalProto())
	}
	return b
}

// UnmarshalFindMissingBlobsResponse decodes missing_blob_digests from FindMissingBlobsResponse.
func UnmarshalFindMissingBlobsResponse(data []byte) ([]RBEDigest, error) {
	return UnmarshalFindMissingBlobsRequest(data)
}

// MarshalBatchUpdateBlobsRequest encodes BatchUpdateBlobsRequest (1: instance_name, 2: repeated Request{1: Digest, 2: data}).
func MarshalBatchUpdateBlobsRequest(instanceName string, blobs map[RBEDigest][]byte) []byte {
	var b []byte
	b = appendProtoString(b, 1, instanceName)
	keys := make([]RBEDigest, 0, len(blobs))
	for d := range blobs {
		keys = append(keys, d)
	}
	slices.SortFunc(keys, compareDigests)
	for _, d := range keys {
		var entry []byte
		entry = appendProtoBytes(entry, 1, d.MarshalProto())
		entry = appendProtoBytes(entry, 2, blobs[d])
		b = appendProtoBytes(b, 2, entry)
	}
	return b
}

// UnmarshalBatchUpdateBlobsRequest decodes BatchUpdateBlobsRequest into a map[RBEDigest][]byte.
func UnmarshalBatchUpdateBlobsRequest(data []byte) (map[RBEDigest][]byte, error) {
	out := make(map[RBEDigest][]byte)
	err := walkProtoFields(data, func(fieldNum int, wireType int, _ uint64, raw []byte) error {
		if fieldNum == 2 && wireType == 2 {
			var d RBEDigest
			var payload []byte
			err := walkProtoFields(raw, func(fn int, wt int, _ uint64, r []byte) error {
				switch fn {
				case 1:
					if wt == 2 {
						var err error
						d, err = UnmarshalRBEDigest(r)
						return err
					}
				case 2:
					if wt == 2 {
						payload = append([]byte(nil), r...)
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			out[d] = payload
		}
		return nil
	})
	return out, err
}

// MarshalBatchUpdateBlobsResponse encodes BatchUpdateBlobsResponse with status code 0 for each digest.
func MarshalBatchUpdateBlobsResponse(digests []RBEDigest) []byte {
	var b []byte
	for _, d := range digests {
		var entry []byte
		entry = appendProtoBytes(entry, 1, d.MarshalProto())
		b = appendProtoBytes(b, 1, entry)
	}
	return b
}

// VerifyBatchUpdateBlobsResponse checks that every per-blob Response in BatchUpdateBlobsResponse succeeded (status.code == 0).
func VerifyBatchUpdateBlobsResponse(data []byte) error {
	return verifyBatchUpdateBlobsResponseDigests(data, nil)
}

func verifyBatchUpdateBlobsResponseDigests(data []byte, wantBlobs map[RBEDigest][]byte) error {
	seen := 0
	var acked map[RBEDigest]bool
	if wantBlobs != nil {
		acked = make(map[RBEDigest]bool, len(wantBlobs))
	}
	err := walkProtoFields(data, func(fieldNum int, wireType int, _ uint64, raw []byte) error {
		if fieldNum == 1 && wireType == 2 {
			seen++
			var d RBEDigest
			var hasDigest bool
			var code uint64
			var msg string
			err := walkProtoFields(raw, func(fn int, wt int, _ uint64, r []byte) error {
				switch fn {
				case 1:
					if wt == 2 {
						var err error
						d, err = UnmarshalRBEDigest(r)
						if err != nil {
							return err
						}
						hasDigest = true
						return nil
					}
				case 2:
					if wt == 2 {
						return walkProtoFields(r, func(sfn int, swt int, sval uint64, sr []byte) error {
							if sfn == 1 && swt == 0 {
								code = sval
							} else if sfn == 2 && swt == 2 {
								msg = string(sr)
							}
							return nil
						})
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if !hasDigest {
				return fmt.Errorf("BatchUpdateBlobs response entry missing digest field")
			}
			if code != 0 {
				return fmt.Errorf("BatchUpdateBlobs failed for %s: code %d (%s)", d, code, msg)
			}
			if wantBlobs != nil {
				if _, ok := wantBlobs[d]; !ok {
					return fmt.Errorf("BatchUpdateBlobs response returned unexpected digest %s", d)
				}
				if acked[d] {
					return fmt.Errorf("BatchUpdateBlobs response contained duplicate acknowledgement for %s", d)
				}
				acked[d] = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if wantBlobs != nil && seen != len(wantBlobs) {
		return fmt.Errorf("BatchUpdateBlobs response count mismatch: got %d responses, want %d", seen, len(wantBlobs))
	}
	return nil
}

// MarshalBatchReadBlobsRequest encodes BatchReadBlobsRequest (1: instance_name, 2: repeated Digest).
func MarshalBatchReadBlobsRequest(instanceName string, digests []RBEDigest) []byte {
	return MarshalFindMissingBlobsRequest(instanceName, digests)
}

// UnmarshalBatchReadBlobsRequest decodes BatchReadBlobsRequest.
func UnmarshalBatchReadBlobsRequest(data []byte) ([]RBEDigest, error) {
	return UnmarshalFindMissingBlobsRequest(data)
}

// MarshalBatchReadBlobsResponse encodes BatchReadBlobsResponse (1: repeated Response{1: Digest, 2: data}).
func MarshalBatchReadBlobsResponse(blobs map[RBEDigest][]byte) []byte {
	var b []byte
	keys := make([]RBEDigest, 0, len(blobs))
	for d := range blobs {
		keys = append(keys, d)
	}
	slices.SortFunc(keys, compareDigests)
	for _, d := range keys {
		var entry []byte
		entry = appendProtoBytes(entry, 1, d.MarshalProto())
		entry = appendProtoBytes(entry, 2, blobs[d])
		b = appendProtoBytes(b, 1, entry)
	}
	return b
}

// UnmarshalBatchReadBlobsResponse decodes BatchReadBlobsResponse and checks per-blob status.code == 0.
func UnmarshalBatchReadBlobsResponse(data []byte) (map[RBEDigest][]byte, error) {
	out := make(map[RBEDigest][]byte)
	err := walkProtoFields(data, func(fieldNum int, wireType int, _ uint64, raw []byte) error {
		if fieldNum == 1 && wireType == 2 {
			var d RBEDigest
			var payload []byte
			var code uint64
			var msg string
			err := walkProtoFields(raw, func(fn int, wt int, _ uint64, r []byte) error {
				switch fn {
				case 1:
					if wt == 2 {
						var err error
						d, err = UnmarshalRBEDigest(r)
						return err
					}
				case 2:
					if wt == 2 {
						payload = append([]byte(nil), r...)
					}
				case 3:
					if wt == 2 {
						return walkProtoFields(r, func(sfn int, swt int, sval uint64, sr []byte) error {
							if sfn == 1 && swt == 0 {
								code = sval
							} else if sfn == 2 && swt == 2 {
								msg = string(sr)
							}
							return nil
						})
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if code != 0 {
				return fmt.Errorf("BatchReadBlobs failed for %s: code %d (%s)", d, code, msg)
			}
			out[d] = payload
		}
		return nil
	})
	return out, err
}

// MarshalByteStreamWriteRequest encodes google.bytestream.WriteRequest (1: resource_name, 2: write_offset, 3: finish_write, 10: data).
func MarshalByteStreamWriteRequest(resourceName string, writeOffset int64, finishWrite bool, data []byte) []byte {
	var b []byte
	b = appendProtoString(b, 1, resourceName)
	b = appendProtoInt64(b, 2, writeOffset)
	b = appendProtoBool(b, 3, finishWrite)
	b = appendProtoBytes(b, 10, data)
	return b
}

// UnmarshalByteStreamWriteRequest decodes google.bytestream.WriteRequest.
func UnmarshalByteStreamWriteRequest(data []byte) (resourceName string, chunk []byte, finish bool, err error) {
	err = walkProtoFields(data, func(fieldNum int, wireType int, val uint64, raw []byte) error {
		switch fieldNum {
		case 1:
			if wireType == 2 {
				resourceName = string(raw)
			}
		case 3:
			if wireType == 0 {
				finish = val != 0
			}
		case 10:
			if wireType == 2 {
				chunk = append([]byte(nil), raw...)
			}
		}
		return nil
	})
	return resourceName, chunk, finish, err
}

// MarshalByteStreamWriteResponse encodes google.bytestream.WriteResponse (1: committed_size).
func MarshalByteStreamWriteResponse(committedSize int64) []byte {
	return appendProtoInt64(nil, 1, committedSize)
}

// UnmarshalByteStreamWriteResponse decodes committed_size (field 1) from google.bytestream.WriteResponse.
func UnmarshalByteStreamWriteResponse(data []byte) (int64, error) {
	var committedSize int64
	err := walkProtoFields(data, func(fieldNum int, wireType int, val uint64, _ []byte) error {
		if fieldNum == 1 && wireType == 0 {
			committedSize = int64(val)
		}
		return nil
	})
	return committedSize, err
}

func verifyByteStreamWriteResponse(frames [][]byte, wantSize int64) error {
	if len(frames) != 1 {
		return fmt.Errorf("ByteStream.Write returned %d response frames, want 1", len(frames))
	}
	committedSize, err := UnmarshalByteStreamWriteResponse(frames[0])
	if err != nil {
		return fmt.Errorf("ByteStream.Write response decode failed: %w", err)
	}
	if committedSize != wantSize {
		return fmt.Errorf("ByteStream.Write committed_size mismatch: got %d, want %d", committedSize, wantSize)
	}
	return nil
}

// MarshalByteStreamReadRequest encodes google.bytestream.ReadRequest (1: resource_name).
func MarshalByteStreamReadRequest(resourceName string) []byte {
	return appendProtoString(nil, 1, resourceName)
}

// UnmarshalByteStreamReadRequest decodes resource_name from google.bytestream.ReadRequest.
func UnmarshalByteStreamReadRequest(data []byte) (string, error) {
	var resName string
	err := walkProtoFields(data, func(fieldNum int, wireType int, _ uint64, raw []byte) error {
		if fieldNum == 1 && wireType == 2 {
			resName = string(raw)
		}
		return nil
	})
	return resName, err
}

// MarshalByteStreamReadResponse encodes google.bytestream.ReadResponse (10: data).
func MarshalByteStreamReadResponse(chunk []byte) []byte {
	return appendProtoBytes(nil, 10, chunk)
}

// UnmarshalByteStreamReadResponse decodes data from google.bytestream.ReadResponse.
func UnmarshalByteStreamReadResponse(data []byte) ([]byte, error) {
	var chunk []byte
	err := walkProtoFields(data, func(fieldNum int, wireType int, _ uint64, raw []byte) error {
		if fieldNum == 10 && wireType == 2 {
			chunk = append(chunk, raw...)
		}
		return nil
	})
	return chunk, err
}

func treeHasCIPDInternalSymlink(tree *RBETree) bool {
	if tree == nil {
		return false
	}
	var checkDir func(relDir string, dir RBEDirectory) bool
	checkDir = func(relDir string, dir RBEDirectory) bool {
		for _, sym := range dir.Symlinks {
			if filepath.IsAbs(sym.Target) {
				continue
			}
			cleaned := filepath.ToSlash(filepath.Clean(filepath.Join(relDir, sym.Target)))
			if cleaned == ".cipd" || strings.HasPrefix(cleaned, ".cipd/") {
				return true
			}
		}
		for _, sub := range dir.Directories {
			subRel := sub.Name
			if relDir != "" {
				subRel = filepath.Join(relDir, sub.Name)
			}
			if checkDir(subRel, sub) {
				return true
			}
		}
		return false
	}
	return checkDir("", tree.Root)
}

const (
	maxRBETreeJSONBytes       = 32 << 20 // 32 MiB
	staleRBECIPDTempDirMaxAge = 6 * time.Hour
)

func isRBEBlobNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *grpcStatusError
	if errors.As(err, &statusErr) && statusErr.code == "5" {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, ": code 5 (") ||
		strings.Contains(msg, "with status 5:") ||
		strings.Contains(msg, "gRPC status 5:") ||
		strings.Contains(msg, "BatchReadBlobs response missing blob ")
}

func resolveAndVerifyInstanceTree(ctx context.Context, rbeClient RBEClient, inst PackageCacheInstance) (*RBETree, error) {
	_, fromHash := SynthesizeABFSMapKey(inst.Name, inst.InstanceID)
	toHashes, err := rbeClient.MapResults(ctx, fromHash)
	if err != nil || len(toHashes) == 0 {
		return nil, err
	}

	// Iterate backwards through all candidate mappings (since cacheman's /map-results
	// may return multiple entries sorted lexicographically by SHA-1 hex, e.g. when an
	// earlier mapping predated the JSON RBETree format).
	for _, toHash := range slices.Backward(toHashes) {
		toObj, ok, err := rbeClient.GetGitObject(ctx, toHash)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		treeDigest, err := DecodeRBEResultGitBlob(toObj)
		if err != nil || treeDigest.Hash == "" || treeDigest.SizeBytes <= 0 || treeDigest.SizeBytes > maxRBETreeJSONBytes {
			continue
		}
		treeBlobMap, readErr := rbeClient.BatchReadBlobs(ctx, []RBEDigest{treeDigest})
		if readErr != nil {
			if isRBEBlobNotFoundError(readErr) {
				continue
			}
			return nil, readErr
		}
		treeBytes, ok := treeBlobMap[treeDigest]
		if !ok {
			continue
		}
		parsedTree, parseErr := UnmarshalRBETree(treeBytes)
		if parseErr != nil || treeHasCIPDInternalSymlink(parsedTree) {
			continue
		}
		allDigests := append(parsedTree.FileDigests(), treeDigest)
		missing, missErr := rbeClient.FindMissingBlobs(ctx, allDigests)
		if missErr != nil {
			return nil, missErr
		}
		if len(missing) > 0 {
			continue
		}
		return parsedTree, nil
	}
	return nil, nil
}

// InstanceFetcher downloads and unpacks a single CIPD package instance into destDir.
type InstanceFetcher func(ctx context.Context, inst PackageCacheInstance, destDir string, fetchTimeout uint) error

// BuildDefaultCIPDInstanceEnsureContent constructs the ephemeral CIPD ensure file
// content used by DefaultCIPDInstanceFetcher.
func BuildDefaultCIPDInstanceEnsureContent(inst PackageCacheInstance, paranoidMode bool) string {
	var content strings.Builder
	for _, plat := range cipd.DefaultPlatforms() {
		fmt.Fprintf(&content, "$VerifiedPlatform %s\n", plat)
	}
	content.WriteString("$OverrideInstallMode copy\n")
	if paranoidMode {
		content.WriteString("$ParanoidMode CheckPresence\n")
	}
	content.WriteString("\n")
	fmt.Fprintf(&content, "%s %s\n", inst.Name, inst.InstanceID)
	return content.String()
}

// DefaultCIPDInstanceFetcher extracts a single CIPD package instance directly into destDir
// using an ephemeral ensure file without touching .jiri_root/packages.
func DefaultCIPDInstanceFetcher(ctx context.Context, inst PackageCacheInstance, destDir string, fetchTimeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}
	ensureFile, err := os.CreateTemp("", "jiri-rbe-ensure-*.ensure")
	if err != nil {
		return err
	}
	ensurePath := ensureFile.Name()
	defer os.Remove(ensurePath)

	paranoidMode := checkout == nil || checkout.CipdParanoidMode
	if _, err := ensureFile.WriteString(BuildDefaultCIPDInstanceEnsureContent(inst, paranoidMode)); err != nil {
		_ = ensureFile.Close()
		return err
	}
	if err := ensureFile.Close(); err != nil {
		return err
	}
	return cipd.Ensure(ctx, ensurePath, destDir, fetchTimeout)
}

func resolveABFSCacheDir(ctx context.Context, rbeClient RBEClient) string {
	if seeder, ok := rbeClient.(interface{ ABFSCacheDir() string }); ok {
		if dir := seeder.ABFSCacheDir(); dir != "" {
			return dir
		}
	}
	if checkout := jiri.CheckoutFromContext(ctx); checkout != nil {
		return checkout.ABFSCacheDir
	}
	return ""
}

func sweepStaleRBECIPDTempDirs(abfsCacheDir string, maxAge time.Duration) {
	if abfsCacheDir == "" || maxAge <= 0 {
		return
	}
	tmpDir := filepath.Join(abfsCacheDir, "tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "jiri-rbe-cipd-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		dirPath := filepath.Join(tmpDir, entry.Name())
		makeDirectoriesWritable(dirPath)
		_ = os.RemoveAll(dirPath)
	}
}

func ensureEmptyARIFile(abfsCacheDir string) error {
	if abfsCacheDir == "" {
		return nil
	}
	dstPath := ABFSARICachePath(abfsCacheDir, EmptyDirectoryDigest)
	if fi, err := os.Stat(dstPath); err == nil && fi.Size() == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), ".ari-empty-*")
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0444); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func makeDirectoriesWritable(rootDir string) {
	_ = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if info, err := d.Info(); err == nil && info.Mode().Perm()&0200 == 0 {
				_ = os.Chmod(p, info.Mode().Perm()|0700)
			}
		}
		return nil
	})
}

func seedLocalARICache(abfsCacheDir string, filePaths map[RBEDigest]string) error {
	if abfsCacheDir == "" || len(filePaths) == 0 {
		return nil
	}
	for d, srcPath := range filePaths {
		if d.SizeBytes == 0 {
			if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
				return err
			}
			continue
		}
		dstPath := ABFSARICachePath(abfsCacheDir, d)
		if fi, err := os.Stat(dstPath); err == nil && fi.Size() == d.SizeBytes {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
			return err
		}
		if err := os.Chmod(srcPath, 0444); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(srcPath, dstPath); err == nil {
			continue
		}
		// Fallback if srcPath was on a different filesystem from abfsCacheDir: stream-copy without loading into memory.
		srcFile, err := os.Open(srcPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), ".ari-tmp-*")
		if err != nil {
			_ = srcFile.Close()
			return err
		}
		tmpName := tmpFile.Name()
		_, copyErr := io.Copy(tmpFile, srcFile)
		_ = srcFile.Close()
		closeErr := tmpFile.Close()
		if copyErr != nil {
			_ = os.Remove(tmpName)
			return copyErr
		}
		if closeErr != nil {
			_ = os.Remove(tmpName)
			return closeErr
		}
		if err := os.Chmod(tmpName, 0444); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, dstPath); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
	}
	return nil
}

func uploadMissingBlobsFromPaths(
	ctx context.Context,
	rbeClient RBEClient,
	missingDigests []RBEDigest,
	filePaths map[RBEDigest]string,
	treeDigest RBEDigest,
	treeBytes []byte,
) error {
	if len(missingDigests) == 0 {
		return nil
	}
	liveClient, isLive := rbeClient.(*LiveRBEClient)
	batchMap := make(map[RBEDigest][]byte)
	var batchBytes int64
	flushBatch := func() error {
		if len(batchMap) == 0 {
			return nil
		}
		if err := rbeClient.BatchUpdateBlobs(ctx, batchMap); err != nil {
			return err
		}
		batchMap = make(map[RBEDigest][]byte)
		batchBytes = 0
		return nil
	}

	for _, d := range missingDigests {
		if d == treeDigest {
			if int64(len(treeBytes)) > rbeBatchMaxSingleBlobBytes {
				if err := flushBatch(); err != nil {
					return err
				}
				if err := rbeClient.BatchUpdateBlobs(ctx, map[RBEDigest][]byte{d: treeBytes}); err != nil {
					return err
				}
				continue
			}
			entryWireBytes := int64(len(treeBytes)) + rbePerBlobWireOverhead
			if (batchBytes+entryWireBytes > rbeBatchMaxTotalBytes || len(batchMap) >= rbeBatchMaxCount) && len(batchMap) > 0 {
				if err := flushBatch(); err != nil {
					return err
				}
			}
			batchMap[d] = treeBytes
			batchBytes += entryWireBytes
			continue
		}

		srcPath, ok := filePaths[d]
		if !ok {
			if d.SizeBytes == 0 && d == EmptyDirectoryDigest {
				continue
			}
			return fmt.Errorf("missing file path for digest %s", d)
		}
		if d.SizeBytes > rbeBatchMaxSingleBlobBytes {
			if err := flushBatch(); err != nil {
				return err
			}
			if isLive {
				if err := liveClient.byteStreamWriteFile(ctx, d, srcPath); err != nil {
					return err
				}
			} else {
				data, err := os.ReadFile(srcPath)
				if err != nil {
					return err
				}
				if err := rbeClient.BatchUpdateBlobs(ctx, map[RBEDigest][]byte{d: data}); err != nil {
					return err
				}
			}
			continue
		}
		entryWireBytes := d.SizeBytes + rbePerBlobWireOverhead
		if (batchBytes+entryWireBytes > rbeBatchMaxTotalBytes || len(batchMap) >= rbeBatchMaxCount) && len(batchMap) > 0 {
			if err := flushBatch(); err != nil {
				return err
			}
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		batchMap[d] = data
		batchBytes += entryWireBytes
	}
	return flushBatch()
}

func populateInstanceTreeFromCIPD(
	ctx context.Context,
	rbeClient RBEClient,
	inst PackageCacheInstance,
	fetchInstance InstanceFetcher,
	fetchTimeout uint,
) (*RBETree, error) {
	abfsCacheDir := resolveABFSCacheDir(ctx, rbeClient)
	tmpBaseDir := ""
	if abfsCacheDir != "" {
		candidateTmp := filepath.Join(abfsCacheDir, "tmp")
		if err := os.MkdirAll(candidateTmp, 0755); err == nil {
			tmpBaseDir = candidateTmp
		}
	}
	tmpInstDir, err := os.MkdirTemp(tmpBaseDir, "jiri-rbe-cipd-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		makeDirectoriesWritable(tmpInstDir)
		_ = os.RemoveAll(tmpInstDir)
	}()

	if err := fetchInstance(ctx, inst, tmpInstDir, fetchTimeout); err != nil {
		return nil, fmt.Errorf("failed to sync CIPD instance %s (%s): %w", inst.Name, inst.InstanceID, err)
	}

	tree, filePaths, err := BuildTreeAndFilePathsFromInstanceDir(tmpInstDir)
	if err != nil {
		return nil, err
	}
	treeBytes := tree.MarshalJSONBytes()
	treeDigest := DigestBytes(treeBytes)

	allUploadDigests := make([]RBEDigest, 0, len(filePaths)+1)
	for d := range filePaths {
		allUploadDigests = append(allUploadDigests, d)
	}
	if _, exists := filePaths[treeDigest]; !exists {
		allUploadDigests = append(allUploadDigests, treeDigest)
	}
	slices.SortFunc(allUploadDigests, compareDigests)

	missingDigests, err := rbeClient.FindMissingBlobs(ctx, allUploadDigests)
	if err != nil {
		return nil, err
	}
	if err := uploadMissingBlobsFromPaths(ctx, rbeClient, missingDigests, filePaths, treeDigest, treeBytes); err != nil {
		return nil, err
	}

	// Ensure any read-only (0555) directories unpacked by CIPD are writable before
	// moving files out of tmpInstDir into <abfsCacheDir>/aris.
	makeDirectoriesWritable(tmpInstDir)

	// Move unpacked files into <abfsCacheDir>/aris/<sha1[:3]>/<sha1[3:]> BEFORE publishing
	// the pointer in abfs-maps so casfs can open them immediately on the same host.
	if err := seedLocalARICache(abfsCacheDir, filePaths); err != nil {
		return nil, err
	}

	// Record the (pkgName, instanceID) -> treeDigest pointer in abfs-maps.
	if err := RecordTreeDigestViaABFSMaps(ctx, rbeClient, inst.Name, inst.InstanceID, treeDigest); err != nil {
		return nil, err
	}
	return tree, nil
}

var (
	destLocksMu sync.Mutex
	destLocks   = make(map[string]*sync.RWMutex)
)

func getInProcDestLock(cleanKey string) *sync.RWMutex {
	destLocksMu.Lock()
	defer destLocksMu.Unlock()
	inProcMu, ok := destLocks[cleanKey]
	if !ok {
		inProcMu = &sync.RWMutex{}
		destLocks[cleanKey] = inProcMu
	}
	return inProcMu
}

func destinationPrefixChain(relPath string) []string {
	cleanRel := filepath.Clean(relPath)
	parts := strings.Split(cleanRel, string(filepath.Separator))
	chain := make([]string, 0, len(parts))
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		chain = append(chain, cur)
	}
	if len(chain) == 0 {
		return []string{cleanRel}
	}
	return chain
}

func acquireSinglePathLock(ctx context.Context, wsRoot, locksDir, relPrefix string, exclusive bool) (func(), error) {
	cleanKey := filepath.Clean(filepath.Join(wsRoot, relPrefix))
	inProcMu := getInProcDestLock(cleanKey)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ok bool
		if exclusive {
			ok = inProcMu.TryLock()
		} else {
			ok = inProcMu.TryRLock()
		}
		if ok {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	unlockInProc := func() {
		if exclusive {
			inProcMu.Unlock()
		} else {
			inProcMu.RUnlock()
		}
	}

	sum := sha1.Sum([]byte(filepath.Clean(relPrefix)))
	lockPath := filepath.Join(locksDir, hex.EncodeToString(sum[:])+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		unlockInProc()
		return nil, err
	}
	flockHow := syscall.LOCK_SH | syscall.LOCK_NB
	if exclusive {
		flockHow = syscall.LOCK_EX | syscall.LOCK_NB
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			unlockInProc()
			return nil, err
		}
		flockErr := syscall.Flock(int(f.Fd()), flockHow)
		if flockErr == nil {
			break
		}
		if !errors.Is(flockErr, syscall.EWOULDBLOCK) && !errors.Is(flockErr, syscall.EAGAIN) && !errors.Is(flockErr, syscall.EINTR) {
			_ = f.Close()
			unlockInProc()
			return nil, flockErr
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			unlockInProc()
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		unlockInProc()
	}, nil
}

func acquireDestinationLock(ctx context.Context, wsRoot, relPath string) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	locksDir := filepath.Join(wsRoot, jiri.RootMetaDir, "locks")
	if err := os.MkdirAll(locksDir, 0755); err != nil {
		return nil, err
	}
	chain := destinationPrefixChain(relPath)
	unlockFns := make([]func(), 0, len(chain))
	releaseAll := func() {
		for _, fn := range slices.Backward(unlockFns) {
			fn()
		}
	}
	for i, prefix := range chain {
		exclusive := i == len(chain)-1
		u, err := acquireSinglePathLock(ctx, wsRoot, locksDir, prefix, exclusive)
		if err != nil {
			releaseAll()
			return nil, err
		}
		unlockFns = append(unlockFns, u)
	}
	return releaseAll, nil
}

func cleanDirPreservingNestedStamps(dir string, isRoot bool) (hasPreservedChild bool, err error) {
	if !isRoot {
		if _, err := os.Lstat(filepath.Join(dir, CacheStampFileName)); err == nil {
			return true, nil
		}
	}
	if info, statErr := os.Lstat(dir); statErr == nil && info.IsDir() && info.Mode().Perm()&0200 == 0 {
		_ = os.Chmod(dir, info.Mode().Perm()|0700)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	for _, entry := range entries {
		if isRoot && entry.Name() == overrideInProgressFileName {
			continue
		}
		entryPath := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			childPreserved, err := cleanDirPreservingNestedStamps(entryPath, false)
			if err != nil {
				return false, err
			}
			if childPreserved {
				hasPreservedChild = true
				continue
			}
			if err := os.RemoveAll(entryPath); err != nil {
				return false, err
			}
		} else {
			if err := os.Remove(entryPath); err != nil && !os.IsNotExist(err) {
				return false, err
			}
		}
	}
	return hasPreservedChild, nil
}

func cleanDestinationPreservingNestedDestinations(destDir string) error {
	fi, err := os.Lstat(destDir)
	if err != nil {
		if os.IsNotExist(err) {
			return os.MkdirAll(destDir, 0755)
		}
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(destDir); err != nil {
			return err
		}
		return os.MkdirAll(destDir, 0755)
	}
	if fi.Mode().Perm()&0200 == 0 {
		_ = os.Chmod(destDir, fi.Mode().Perm()|0700)
	}
	if err := os.Remove(filepath.Join(destDir, CacheStampFileName)); err != nil && !os.IsNotExist(err) {
		return err
	}
	if _, err := cleanDirPreservingNestedStamps(destDir, true); err != nil {
		return err
	}
	return os.MkdirAll(destDir, 0755)
}

func deleteCasfsARIPrefix(casfsARIs map[string]string, relPrefix string) {
	prefix := relPrefix + string(filepath.Separator)
	for k := range casfsARIs {
		if strings.HasPrefix(k, prefix) {
			delete(casfsARIs, k)
		}
	}
}

func pruneOverwrittenCasfsARIs(casfsARIs map[string]string, tree *RBETree) {
	if tree == nil || len(casfsARIs) == 0 {
		return
	}
	var walk func(relDir string, dir RBEDirectory)
	walk = func(relDir string, dir RBEDirectory) {
		if relDir != "" {
			delete(casfsARIs, relDir)
		}
		for _, f := range dir.Files {
			relPath := f.Name
			if relDir != "" {
				relPath = filepath.Join(relDir, f.Name)
			}
			delete(casfsARIs, relPath)
			deleteCasfsARIPrefix(casfsARIs, relPath)
		}
		for _, s := range dir.Symlinks {
			relPath := s.Name
			if relDir != "" {
				relPath = filepath.Join(relDir, s.Name)
			}
			delete(casfsARIs, relPath)
			deleteCasfsARIPrefix(casfsARIs, relPath)
		}
		for _, sub := range dir.Directories {
			subRel := sub.Name
			if relDir != "" {
				subRel = filepath.Join(relDir, sub.Name)
			}
			walk(subRel, sub)
		}
	}
	walk("", tree.Root)
}

func treeContainsEmptyFile(tree *RBETree) bool {
	if tree == nil {
		return false
	}
	for _, d := range tree.FileDigests() {
		if d.SizeBytes == 0 {
			return true
		}
	}
	return false
}

// EnsureDestinationViaRBE ensures that a WorkspaceDestination is materialized using
// the Option 1 hybrid abfs-maps pointer ("cipd-rbe-req:v1:..." -> "cipd-rbe-tree:v1:...")
// and RBE CAS blobs as a read-through / write-back cache, with casfs.ari_size
// virtualization and periodic stamp TTL refresh.
//
// On a cold RBE miss (or partial blob eviction during TTL refresh), each missing
// CIPD instance is unpacked into an ephemeral temporary directory and cleaned up
// immediately after uploading its blobs to RBE CAS, never touching .jiri_root/packages.
func EnsureDestinationViaRBE(
	ctx context.Context,
	wsRoot string,
	dest WorkspaceDestination,
	rbeClient RBEClient,
	fetchInstance InstanceFetcher,
	setXattr func(path, attr string, data []byte) error,
	fetchTimeout uint,
	ttlRefresh time.Duration,
) (cacheHits, cacheMisses int, err error) {
	if len(dest.Instances) == 0 {
		return 0, 0, nil
	}
	if dest.OverrideAbsDir != "" {
		return 0, 0, fmt.Errorf("rbe-casfs prebuilt provider does not support OverrideAbsDir (%q)", dest.OverrideAbsDir)
	}
	if err := dest.validatePath(wsRoot); err != nil {
		return 0, 0, err
	}
	if fetchInstance == nil {
		fetchInstance = DefaultCIPDInstanceFetcher
	}

	abfsCacheDir := resolveABFSCacheDir(ctx, rbeClient)
	destDir := dest.AbsDir(wsRoot)
	stamp := dest.Stamp(wsRoot)
	if fi, err := os.Lstat(destDir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 && stamp.MatchesDestinationMode(dest, true) && dest.hasRequiredPaths(wsRoot) {
		if !stamp.NeedsTTLRefresh(ttlRefresh, time.Now()) {
			if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
				return 0, 0, err
			}
			return 0, 0, nil
		}
	}

	unlock, err := acquireDestinationLock(ctx, wsRoot, dest.RelPath)
	if err != nil {
		return 0, 0, err
	}
	defer unlock()

	// Re-check the destination stamp after acquiring the exclusive destination lock
	// so concurrent callers that waited for the first caller to materialize or refresh
	// destDir return immediately without wiping it.
	fi, fiErr := os.Lstat(destDir)
	stampValid := fiErr == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 && stamp.MatchesDestinationMode(dest, true) && dest.hasRequiredPaths(wsRoot)
	now := time.Now()
	if stampValid && !stamp.NeedsTTLRefresh(ttlRefresh, now) {
		if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
			return 0, 0, err
		}
		return 0, 0, nil
	}

	resolvedTrees := make([]*RBETree, len(dest.Instances))
	allAlive := true
	for i, inst := range dest.Instances {
		hitTree, err := resolveAndVerifyInstanceTree(ctx, rbeClient, inst)
		if err != nil {
			return 0, 0, err
		}
		resolvedTrees[i] = hitTree
		if hitTree == nil {
			allAlive = false
		}
	}
	if stampValid && allAlive {
		if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
			return 0, 0, err
		}
		if err := stamp.Touch(now); err != nil {
			return 0, 0, err
		}
		return len(dest.Instances), 0, nil
	}

	for i, inst := range dest.Instances {
		if resolvedTrees[i] != nil {
			if treeContainsEmptyFile(resolvedTrees[i]) {
				if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
					return cacheHits, cacheMisses, err
				}
			}
			cacheHits++
			continue
		}
		tree, err := populateInstanceTreeFromCIPD(ctx, rbeClient, inst, fetchInstance, fetchTimeout)
		if err != nil {
			return cacheHits, cacheMisses, err
		}
		resolvedTrees[i] = tree
		cacheMisses++
	}

	if err := cleanDestinationPreservingNestedDestinations(destDir); err != nil {
		return cacheHits, cacheMisses, err
	}

	casfsARIs := make(map[string]string)
	baseSetXattr := setXattr
	if baseSetXattr == nil {
		baseSetXattr = defaultSetCasfsXattr
	}
	effectiveSetXattr := func(path, attr string, data []byte) error {
		if attr == CasfsARISizeXattr {
			if rel, relErr := filepath.Rel(destDir, path); relErr == nil {
				casfsARIs[filepath.Clean(rel)] = string(data)
			}
		}
		return baseSetXattr(path, attr, data)
	}

	for _, tree := range resolvedTrees {
		pruneOverwrittenCasfsARIs(casfsARIs, tree)
		if err := MaterializeRBETreeVirtual(destDir, tree, effectiveSetXattr); err != nil {
			return cacheHits, cacheMisses, err
		}
	}

	if err := stamp.WriteWithMode(dest, true, casfsARIs); err != nil {
		return cacheHits, cacheMisses, err
	}
	return cacheHits, cacheMisses, nil
}

// Low-level zero-dependency protobuf wire format helpers.

func appendProtoTag(b []byte, fieldNum int, wireType int) []byte {
	return binary.AppendUvarint(b, uint64(fieldNum<<3|wireType))
}

func appendProtoInt64(b []byte, fieldNum int, v int64) []byte {
	if v == 0 {
		return b
	}
	b = appendProtoTag(b, fieldNum, 0)
	return binary.AppendUvarint(b, uint64(v))
}

func appendProtoBool(b []byte, fieldNum int, v bool) []byte {
	if !v {
		return b
	}
	b = appendProtoTag(b, fieldNum, 0)
	return append(b, 1)
}

func appendProtoString(b []byte, fieldNum int, s string) []byte {
	if s == "" {
		return b
	}
	b = appendProtoTag(b, fieldNum, 2)
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func appendProtoBytes(b []byte, fieldNum int, data []byte) []byte {
	if len(data) == 0 {
		return b
	}
	b = appendProtoTag(b, fieldNum, 2)
	b = binary.AppendUvarint(b, uint64(len(data)))
	return append(b, data...)
}

func walkProtoFields(data []byte, fn func(fieldNum int, wireType int, val uint64, raw []byte) error) error {
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 {
			return fmt.Errorf("invalid protobuf field tag varint")
		}
		data = data[n:]
		fieldNum := int(tag >> 3)
		wireType := int(tag & 7)
		if fieldNum <= 0 {
			return fmt.Errorf("invalid protobuf field number %d", fieldNum)
		}

		switch wireType {
		case 0: // Varint
			v, m := binary.Uvarint(data)
			if m <= 0 {
				return fmt.Errorf("invalid protobuf varint for field %d", fieldNum)
			}
			data = data[m:]
			if err := fn(fieldNum, wireType, v, nil); err != nil {
				return err
			}
		case 1: // 64-bit
			if len(data) < 8 {
				return fmt.Errorf("truncated 64-bit field %d", fieldNum)
			}
			v := binary.LittleEndian.Uint64(data[:8])
			data = data[8:]
			if err := fn(fieldNum, wireType, v, nil); err != nil {
				return err
			}
		case 2: // Length-delimited
			length, m := binary.Uvarint(data)
			if m <= 0 || uint64(len(data)-m) < length {
				return fmt.Errorf("invalid length-delimited field %d", fieldNum)
			}
			data = data[m:]
			raw := data[:length]
			data = data[length:]
			if err := fn(fieldNum, wireType, 0, raw); err != nil {
				return err
			}
		case 5: // 32-bit
			if len(data) < 4 {
				return fmt.Errorf("truncated 32-bit field %d", fieldNum)
			}
			v := uint64(binary.LittleEndian.Uint32(data[:4]))
			data = data[4:]
			if err := fn(fieldNum, wireType, v, nil); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported protobuf wire type %d for field %d", wireType, fieldNum)
		}
	}
	return nil
}
