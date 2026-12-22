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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/log"
)

// CasfsARISizeXattr is the extended attribute name recognized by casfs to bind
// an empty file inode to a lazy RBE CAS artifact ("rbe:<sha256>:<size>:<size>").
const CasfsARISizeXattr = "casfs.ari_size"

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
	RBEInstance string       `json:"rbe_instance,omitempty"`
	Root        RBEDirectory `json:"root"`
}

// MarshalJSONBytes serializes RBETree deterministically as JSON bytes.
func (t *RBETree) MarshalJSONBytes() []byte {
	b, _ := json.Marshal(t)
	return b
}

// UnmarshalRBETree decodes and validates an RBETree from JSON bytes.
func UnmarshalRBETree(data []byte) (*RBETree, error) {
	var raw struct {
		RBEInstance string        `json:"rbe_instance,omitempty"`
		Root        *RBEDirectory `json:"root"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw.Root == nil {
		return nil, fmt.Errorf("invalid RBETree JSON: missing required \"root\" field")
	}
	out := &RBETree{
		RBEInstance: strings.TrimSpace(raw.RBEInstance),
		Root:        *raw.Root,
	}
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

const maxRBETreeSymlinkHops = 40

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

// RBEClient defines the read-only prebuilt tree index and REAPI v2
// ContentAddressableStorage residency check operations used by Jiri's
// casfs prebuilt virtualization.
type RBEClient interface {
	InstanceName() string
	ResolvePrebuiltTree(ctx context.Context, inst PackageCacheInstance) (*RBETree, error)
	FindMissingBlobs(ctx context.Context, digests []RBEDigest) ([]RBEDigest, error)
}

const (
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
	// maxRBETreeJSONBytes bounds the size of an RBETree JSON fetched from a PrebuiltTreeIndex.
	maxRBETreeJSONBytes = 32 << 20 // 32 MiB
)

// LiveRBEClientOptions configures a LiveRBEClient backed by a PrebuiltTreeIndex
// and Google RBE CAS over HTTP/2 gRPC.
type LiveRBEClientOptions struct {
	InstanceName      string
	ServiceAddr       string
	BaseURL           string
	ABFSCacheDir      string
	PrebuiltTreeIndex *PrebuiltTreeIndex
	HTTPClient        *http.Client
	TokenSource       func(ctx context.Context) (string, error)
	RetryBaseDelay    time.Duration
}

// LiveRBEClient implements RBEClient against a PrebuiltTreeIndex and Google
// RBE CAS (FindMissingBlobs) over HTTP/2 gRPC.
type LiveRBEClient struct {
	instanceName     string
	baseURL          string
	abfsCacheDir     string
	httpClient       *http.Client
	tokenSource      func(ctx context.Context) (string, error)
	retryBaseDelay   time.Duration
	findMissingCalls atomic.Int64
	prebuiltIndex    *PrebuiltTreeIndex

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
	hc := opts.HTTPClient
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ForceAttemptHTTP2 = true
		hc = &http.Client{
			Transport: tr,
			Timeout:   10 * time.Minute,
		}
	}
	retryBaseDelay := opts.RetryBaseDelay
	if retryBaseDelay <= 0 {
		retryBaseDelay = rbeDefaultRetryBaseDelay
	}
	c := &LiveRBEClient{
		instanceName:   inst,
		baseURL:        baseURL,
		abfsCacheDir:   opts.ABFSCacheDir,
		httpClient:     hc,
		retryBaseDelay: retryBaseDelay,
		prebuiltIndex:  opts.PrebuiltTreeIndex,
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

// ABFSCacheDir returns the local ABFS cache directory configured on this LiveRBEClient.
func (c *LiveRBEClient) ABFSCacheDir() string {
	return c.abfsCacheDir
}

// ResolvePrebuiltTree resolves inst's tree from the configured
// PrebuiltTreeIndex. It returns (nil, nil) if no index is configured or the
// index has no manifest for inst.
func (c *LiveRBEClient) ResolvePrebuiltTree(ctx context.Context, inst PackageCacheInstance) (*RBETree, error) {
	if c.prebuiltIndex == nil {
		return nil, nil
	}
	return c.prebuiltIndex.Resolve(ctx, inst)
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
// It requires PrebuiltTreeIndex and ABFSCacheDir to be configured, and
// auto-discovers RBEInstance and RBERemote from cacheman's /read-config
// endpoint on <abfsCacheDir>/http.socket.
func NewRBEClientForCheckout(checkout *jiri.Checkout) (RBEClient, error) {
	if checkout == nil || strings.TrimSpace(checkout.PrebuiltTreeIndex) == "" {
		return nil, fmt.Errorf("prebuilt tree index is not configured")
	}
	if checkout.ABFSCacheDir == "" {
		return nil, fmt.Errorf("prebuilt_tree_index requires -abfs-cache-dir to be configured via 'jiri init'")
	}
	cmCfg, err := ReadCachemanConfig(context.Background(), checkout.ABFSCacheDir)
	if err != nil {
		return nil, fmt.Errorf("failed to auto-discover RBE configuration from cacheman (%w); ensure RBEInstance and RBERemote are configured in your ABFS instance ('abfs init --rbe-instance=... --rbe-remote=...')", err)
	}
	rbeInstance := strings.TrimSpace(cmCfg.RBEInstance)
	rbeService := strings.TrimSpace(cmCfg.RBERemote)
	if rbeInstance == "" || rbeService == "" {
		return nil, fmt.Errorf("cacheman /read-config returned empty RBEInstance (%q) or RBERemote (%q); configure them in your ABFS instance ('abfs init --rbe-instance=... --rbe-remote=...')", rbeInstance, rbeService)
	}
	c := NewLiveRBEClient(LiveRBEClientOptions{
		InstanceName: rbeInstance,
		ServiceAddr:  rbeService,
		ABFSCacheDir: checkout.ABFSCacheDir,
	})
	idx, err := NewPrebuiltTreeIndex(strings.TrimSpace(checkout.PrebuiltTreeIndex), "", c.httpClient, c.tokenSource)
	if err != nil {
		return nil, err
	}
	idx.invalidateToken = c.invalidateCachedToken
	idx.retryBaseDelay = c.retryBaseDelay
	c.prebuiltIndex = idx
	return c, nil
}

type grpcStatusError struct {
	code    string
	message string
}

func (e *grpcStatusError) Error() string {
	return fmt.Sprintf("gRPC status %s: %s", e.code, e.message)
}

type httpStatusCoder interface {
	httpStatusCode() int
}

type rbeHTTPStatusError struct {
	rpcPath    string
	statusCode int
	body       string
}

func (e *rbeHTTPStatusError) Error() string {
	return fmt.Sprintf("RBE gRPC %s HTTP %d: %s", e.rpcPath, e.statusCode, e.body)
}

func (e *rbeHTTPStatusError) httpStatusCode() int {
	return e.statusCode
}

func isUnauthenticatedRBEError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *grpcStatusError
	if errors.As(err, &statusErr) && statusErr.code == "16" {
		return true
	}
	var httpErr httpStatusCoder
	if errors.As(err, &httpErr) && httpErr.httpStatusCode() == http.StatusUnauthorized {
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
	var httpErr httpStatusCoder
	if errors.As(err, &httpErr) {
		switch httpErr.httpStatusCode() {
		case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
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

func retryWithBackoff(ctx context.Context, baseDelay time.Duration, fn func() error) error {
	authRetried := false
	transientRetries := 0
	delay := baseDelay
	if delay <= 0 {
		delay = rbeDefaultRetryBaseDelay
	}
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return err
			}
			return ctxErr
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

func (c *LiveRBEClient) retryRBERPC(ctx context.Context, fn func() error) error {
	return retryWithBackoff(ctx, c.retryBaseDelay, fn)
}

func (c *LiveRBEClient) invokeGRPCUnary(ctx context.Context, rpcPath string, reqMsg []byte) ([]byte, error) {
	framed := frameGRPCMessage(reqMsg)
	var respFrame []byte
	err := c.retryRBERPC(ctx, func() error {
		respFrame = nil
		token, err := c.tokenSource(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+rpcPath, bytes.NewReader(framed))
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

		var frames [][]byte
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
			frames = append(frames, payload)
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
		if len(frames) != 1 {
			return fmt.Errorf("RBE gRPC unary %s returned %d frames, want 1", rpcPath, len(frames))
		}
		respFrame = frames[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return respFrame, nil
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

// REAPI v2 protobuf wire helpers.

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

// resolveAndVerifyInstanceTree returns inst's tree from rbeClient's
// PrebuiltTreeIndex if it has a valid tree matching rbeClient.InstanceName()
// (when rbe_instance is set) and all of the tree's blobs are present in CAS.
// Index errors and rbe_instance mismatches are logged and treated as a miss
// unless ctx is done.
func resolveAndVerifyInstanceTree(ctx context.Context, rbeClient RBEClient, inst PackageCacheInstance) (*RBETree, error) {
	if rbeClient == nil {
		return nil, nil
	}
	tree, err := rbeClient.ResolvePrebuiltTree(ctx, inst)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Warningf(ctx, "ignoring prebuilt tree index for %s@%s: %v", inst.Name, inst.InstanceID, err)
		return nil, nil
	}
	if tree == nil {
		return nil, nil
	}
	if tree.RBEInstance != "" && tree.RBEInstance != rbeClient.InstanceName() {
		log.Warningf(ctx, "ignoring prebuilt tree index for %s@%s: rbe_instance mismatch (index %q, client %q)", inst.Name, inst.InstanceID, tree.RBEInstance, rbeClient.InstanceName())
		return nil, nil
	}
	if digests := tree.FileDigests(); len(digests) > 0 {
		missing, err := rbeClient.FindMissingBlobs(ctx, digests)
		if err != nil {
			return nil, err
		}
		if len(missing) > 0 {
			return nil, nil
		}
	}
	return tree, nil
}

// InstanceFetcher downloads and unpacks a single CIPD package instance into destDir.
type InstanceFetcher func(ctx context.Context, inst PackageCacheInstance, destDir string, fetchTimeout uint) error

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

func packageCacheDirForWorkspace(ctx context.Context, wsRoot string) string {
	if checkout := jiri.CheckoutFromContext(ctx); checkout != nil && filepath.Clean(checkout.Root) == filepath.Clean(wsRoot) {
		if dir := checkout.PackageCacheDir(); dir != "" {
			return dir
		}
	}
	return filepath.Join(wsRoot, jiri.RootMetaDir, "packages")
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

// EnsureDestinationViaRBE ensures that a WorkspaceDestination is materialized
// via the configured prebuilt tree index and RBE CAS with casfs.ari_size
// virtualization and periodic stamp TTL refresh.
//
// If any instance in dest misses the prebuilt tree index (404, index error,
// rbe_instance mismatch, or missing CAS blobs), the entire destination falls
// back to plain physical CIPD materialization (Virtualized: false) via
// CIPDPrebuiltProvider without writing to RBE CAS.
func EnsureDestinationViaRBE(
	ctx context.Context,
	wsRoot string,
	dest WorkspaceDestination,
	rbeClient RBEClient,
	fetchInstance InstanceFetcher,
	setXattr func(path, attr string, data []byte) error,
	fetchTimeout uint,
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

	abfsCacheDir := resolveABFSCacheDir(ctx, rbeClient)
	destDir := dest.AbsDir(wsRoot)
	stamp := dest.Stamp(wsRoot)
	if fi, err := os.Lstat(destDir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 && stamp.MatchesDestinationMode(dest, true) && dest.hasRequiredPaths(wsRoot) {
		if !stamp.NeedsTTLRefresh(jiri.DefaultPrebuiltTTLRefresh, time.Now()) {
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
	if stampValid && !stamp.NeedsTTLRefresh(jiri.DefaultPrebuiltTTLRefresh, now) {
		if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
			return 0, 0, err
		}
		return 0, 0, nil
	}

	resolvedTrees := make([]*RBETree, len(dest.Instances))
	allResolved := true
	for i, inst := range dest.Instances {
		hitTree, err := resolveAndVerifyInstanceTree(ctx, rbeClient, inst)
		if err != nil {
			return 0, 0, err
		}
		resolvedTrees[i] = hitTree
		if hitTree != nil {
			cacheHits++
		} else {
			cacheMisses++
			allResolved = false
		}
	}

	if allResolved {
		if stampValid {
			if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
				return 0, 0, err
			}
			if err := stamp.Touch(now); err != nil {
				return 0, 0, err
			}
			return cacheHits, 0, nil
		}

		for _, tree := range resolvedTrees {
			if treeContainsEmptyFile(tree) {
				if err := ensureEmptyARIFile(abfsCacheDir); err != nil {
					return cacheHits, 0, err
				}
				break
			}
		}

		if err := cleanDestinationPreservingNestedDestinations(destDir); err != nil {
			return cacheHits, 0, err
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
				return cacheHits, 0, err
			}
		}

		if err := stamp.WriteWithMode(dest, true, casfsARIs); err != nil {
			return cacheHits, 0, err
		}
		return cacheHits, 0, nil
	}

	// All-or-nothing per destination: fall back to plain CIPD materialization
	// (real physical files, Virtualized=false) without touching RBE CAS.
	cipdProvider := &CIPDPrebuiltProvider{
		cache:           NewPackageCache(packageCacheDirForWorkspace(ctx, wsRoot)),
		instanceFetcher: fetchInstance,
	}
	if err := cipdProvider.EnsureDestinations(ctx, wsRoot, []WorkspaceDestination{dest}, fetchTimeout); err != nil {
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
			v := binary.LittleEndian.Uint32(data[:4])
			data = data[4:]
			if err := fn(fieldNum, wireType, uint64(v), nil); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported protobuf wire type %d for field %d", wireType, fieldNum)
		}
	}
	return nil
}
