// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.fuchsia.dev/jiri"
)

func makeTestTree(rbeInstance string) *RBETree {
	return &RBETree{
		RBEInstance: rbeInstance,
		Root: RBEDirectory{
			Files: []RBEFileNode{
				{Name: "empty-file", Digest: DigestBytes(nil)},
			},
			Directories: []RBEDirectory{
				{
					Name: ".versions",
					Files: []RBEFileNode{
						{
							Name:   "clang.cipd_version",
							Digest: DigestBytes([]byte(`{"package_name":"fuchsia/third_party/clang/linux-amd64","instance_id":"IID"}`)),
						},
					},
				},
				{
					Name: "bin",
					Files: []RBEFileNode{
						{Name: "clang", Digest: DigestBytes([]byte("ELF clang")), IsExecutable: true},
					},
					Symlinks: []RBESymlinkNode{
						{Name: "clang++", Target: "clang"},
					},
				},
				{
					Name: "include",
					Directories: []RBEDirectory{
						{Name: "empty"},
					},
				},
				{
					Name: "lib",
					Files: []RBEFileNode{
						{Name: "libc++.so.1", Digest: DigestBytes([]byte("ELF libc++"))},
					},
				},
				{
					Name: "share",
					Directories: []RBEDirectory{
						{Name: "a", Files: []RBEFileNode{{Name: "README", Digest: DigestBytes([]byte("same"))}}},
						{Name: "b", Files: []RBEFileNode{{Name: "README", Digest: DigestBytes([]byte("same"))}}},
					},
				},
			},
		},
	}
}

type fakeGCS struct {
	mu       sync.Mutex
	objects  map[string][]byte // "<bucket>/<object>" -> bytes
	status   int               // if non-zero, returned for every request
	requests []string
	auth     []string
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if f.status != 0 {
		http.Error(w, "injected failure", f.status)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/storage/v1/b/")
	bucket, object, _ := strings.Cut(rest, "/o/")
	if !ok || r.URL.Query().Get("alt") != "media" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	data, ok := f.objects[bucket+"/"+object]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(data)
}

func newTestIndex(t *testing.T, gcs *fakeGCS) *PrebuiltTreeIndex {
	t.Helper()
	srv := httptest.NewServer(gcs)
	t.Cleanup(srv.Close)
	idx, err := NewPrebuiltTreeIndex("gs://test-bucket/tbi/prebuilt", srv.URL, srv.Client(), func(context.Context) (string, error) { return "test-token", nil })
	if err != nil {
		t.Fatal(err)
	}
	idx.retryBaseDelay = time.Millisecond
	return idx
}

var testInst = PackageCacheInstance{Name: "fuchsia/third_party/clang/linux-amd64", Version: "git_revision:abc", InstanceID: "frpHngRWAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAC"}

func testObject(inst PackageCacheInstance) string {
	return "test-bucket/tbi/prebuilt/" + inst.Name + "/" + inst.InstanceID + ".json"
}

func TestPrebuiltTreeIndex_Resolve(t *testing.T) {
	t.Parallel()
	want := makeTestTree("")
	gcs := &fakeGCS{objects: map[string][]byte{testObject(testInst): want.MarshalJSONBytes()}}
	idx := newTestIndex(t, gcs)
	ctx := context.Background()

	got, err := idx.Resolve(ctx, testInst)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Resolve tree (-want +got):\n%s", diff)
	}
	wantReq := "/storage/v1/b/test-bucket/o/tbi%2Fprebuilt%2Ffuchsia%2Fthird_party%2Fclang%2Flinux-amd64%2F" + testInst.InstanceID + ".json?alt=media"
	if len(gcs.requests) != 1 || gcs.requests[0] != wantReq || gcs.auth[0] != "Bearer test-token" {
		t.Errorf("requests = %q (auth %q), want [%q] with bearer token", gcs.requests, gcs.auth, wantReq)
	}

	// Optional rbe_instance field round-trips cleanly.
	withInst := testInst
	withInst.InstanceID = "withRBEInstanceAAAAAAAAAAAAAAAAAAAAAAAAAAAAC"
	wantWithRBE := makeTestTree("projects/test-rbe/instances/default")
	gcs.objects[testObject(withInst)] = wantWithRBE.MarshalJSONBytes()
	gotWithRBE, err := idx.Resolve(ctx, withInst)
	if err != nil {
		t.Fatalf("Resolve(with rbe_instance): %v", err)
	}
	if diff := cmp.Diff(wantWithRBE, gotWithRBE); diff != "" {
		t.Errorf("Resolve(with rbe_instance) diff (-want +got):\n%s", diff)
	}

	// A pin that was never hydrated is a miss, not an error.
	other := testInst
	other.InstanceID = "notHydratedAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAC"
	if got, err := idx.Resolve(ctx, other); got != nil || err != nil {
		t.Errorf("Resolve(unhydrated) = %v, %v; want nil, nil", got, err)
	}

	// Escaping symlinks are rejected by Validate.
	bad := testInst
	bad.InstanceID = "escapingAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAC"
	gcs.objects[testObject(bad)] = []byte(`{"root":{"symlinks":[{"name":"x","target":"../../etc/passwd"}]}}`)
	if _, err := idx.Resolve(ctx, bad); err == nil || !strings.Contains(err.Error(), "escapes destination directory") {
		t.Errorf("Resolve(escaping symlink) error = %v, want it to escape", err)
	}

	gcs.status = http.StatusForbidden
	if _, err := idx.Resolve(ctx, testInst); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("Resolve(403) error = %v, want HTTP 403", err)
	}
}

func TestNewPrebuiltTreeIndex_RejectsBadURL(t *testing.T) {
	t.Parallel()
	for _, u := range []string{"", "https://bucket/prefix", "gs://", "gs:///prefix"} {
		if _, err := NewPrebuiltTreeIndex(u, "", nil, nil); err == nil {
			t.Errorf("NewPrebuiltTreeIndex(%q) succeeded, want error", u)
		}
	}
}

// fakeIndexRBEClient is a read-only in-memory RBEClient backed by a prebuilt
// tree index and CAS residency set.
type fakeIndexRBEClient struct {
	mu           sync.Mutex
	instanceName string
	cas          map[RBEDigest]bool
	index        func(ctx context.Context, inst PackageCacheInstance) (*RBETree, error)
}

func (c *fakeIndexRBEClient) InstanceName() string {
	if c.instanceName != "" {
		return c.instanceName
	}
	return "projects/test-rbe/instances/default"
}

func (c *fakeIndexRBEClient) ResolvePrebuiltTree(ctx context.Context, inst PackageCacheInstance) (*RBETree, error) {
	if c.index == nil {
		return nil, nil
	}
	return c.index(ctx, inst)
}

func (c *fakeIndexRBEClient) FindMissingBlobs(_ context.Context, digests []RBEDigest) ([]RBEDigest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var missing []RBEDigest
	for _, d := range digests {
		if d.SizeBytes == 0 && d.Hash == EmptyDirectoryDigest.Hash {
			continue
		}
		if !c.cas[d] {
			missing = append(missing, d)
		}
	}
	return missing, nil
}

func casWith(tree *RBETree) map[RBEDigest]bool {
	cas := map[RBEDigest]bool{}
	for _, d := range tree.FileDigests() {
		cas[d] = true
	}
	return cas
}

func TestResolveAndVerifyInstanceTree_PrebuiltTreeIndex(t *testing.T) {
	t.Parallel()
	tree := makeTestTree("")
	ctx := context.Background()

	t.Run("hit without rbe_instance (backwards compatible)", func(t *testing.T) {
		c := &fakeIndexRBEClient{cas: casWith(tree), index: func(context.Context, PackageCacheInstance) (*RBETree, error) { return tree, nil }}
		got, err := resolveAndVerifyInstanceTree(ctx, c, testInst)
		if err != nil || got != tree {
			t.Fatalf("resolveAndVerifyInstanceTree = %v, %v; want index tree", got, err)
		}
	})
	t.Run("hit with matching rbe_instance", func(t *testing.T) {
		matching := makeTestTree("projects/test-rbe/instances/default")
		c := &fakeIndexRBEClient{
			instanceName: "projects/test-rbe/instances/default",
			cas:          casWith(matching),
			index:        func(context.Context, PackageCacheInstance) (*RBETree, error) { return matching, nil },
		}
		got, err := resolveAndVerifyInstanceTree(ctx, c, testInst)
		if err != nil || got != matching {
			t.Fatalf("resolveAndVerifyInstanceTree(matching rbe_instance) = %v, %v; want index tree", got, err)
		}
	})
	t.Run("mismatched rbe_instance is treated as a miss", func(t *testing.T) {
		mismatched := makeTestTree("projects/other-rbe/instances/default")
		c := &fakeIndexRBEClient{
			instanceName: "projects/test-rbe/instances/default",
			cas:          casWith(mismatched),
			index:        func(context.Context, PackageCacheInstance) (*RBETree, error) { return mismatched, nil },
		}
		got, err := resolveAndVerifyInstanceTree(ctx, c, testInst)
		if err != nil || got != nil {
			t.Errorf("resolveAndVerifyInstanceTree(mismatched rbe_instance) = %v, %v; want nil, nil", got, err)
		}
	})
	t.Run("evicted blob is a miss", func(t *testing.T) {
		cas := casWith(tree)
		for _, d := range tree.FileDigests() {
			if d.SizeBytes > 0 {
				delete(cas, d)
				break
			}
		}
		c := &fakeIndexRBEClient{cas: cas, index: func(context.Context, PackageCacheInstance) (*RBETree, error) { return tree, nil }}
		got, err := resolveAndVerifyInstanceTree(ctx, c, testInst)
		if err != nil || got != nil {
			t.Errorf("resolveAndVerifyInstanceTree = %v, %v; want nil, nil", got, err)
		}
	})
	t.Run("index error is a miss", func(t *testing.T) {
		c := &fakeIndexRBEClient{cas: casWith(tree), index: func(context.Context, PackageCacheInstance) (*RBETree, error) { return nil, fmt.Errorf("HTTP 503") }}
		got, err := resolveAndVerifyInstanceTree(ctx, c, testInst)
		if err != nil || got != nil {
			t.Errorf("resolveAndVerifyInstanceTree = %v, %v; want nil, nil", got, err)
		}
	})
	t.Run("canceled context returns ctx.Err instead of falling back", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		c := &fakeIndexRBEClient{cas: casWith(tree), index: func(ctx context.Context, _ PackageCacheInstance) (*RBETree, error) { return nil, ctx.Err() }}
		got, err := resolveAndVerifyInstanceTree(canceledCtx, c, testInst)
		if !errors.Is(err, context.Canceled) || got != nil {
			t.Errorf("resolveAndVerifyInstanceTree = %v, %v; want nil, context.Canceled", got, err)
		}
	})
}

func TestEnsureDestinationViaRBE_PrebuiltTreeIndexHit(t *testing.T) {
	t.Parallel()
	tree := makeTestTree("")
	gcs := &fakeGCS{objects: map[string][]byte{testObject(testInst): tree.MarshalJSONBytes()}}
	idx := newTestIndex(t, gcs)
	c := &fakeIndexRBEClient{
		cas: casWith(tree),
		index: func(ctx context.Context, inst PackageCacheInstance) (*RBETree, error) {
			return idx.Resolve(ctx, inst)
		},
	}

	root := t.TempDir()
	dest := WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", "third_party", "clang", "linux-x64"),
		Instances: []PackageCacheInstance{testInst},
	}
	xattrs := map[string]string{}
	var mu sync.Mutex
	recordXattr := func(path, attr string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		xattrs[rel+"#"+attr] = string(data)
		return nil
	}
	failFetcher := func(_ context.Context, inst PackageCacheInstance, _ string, _ uint) error {
		return fmt.Errorf("CIPD must not be fetched on an index hit (%s)", inst.Name)
	}

	hits, misses, err := EnsureDestinationViaRBE(context.Background(), root, dest, c, failFetcher, recordXattr, 5)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE: %v", err)
	}
	if hits != 1 || misses != 0 {
		t.Errorf("hits=%d misses=%d; want 1, 0", hits, misses)
	}
	if _, err := os.Stat(filepath.Join(root, jiri.RootMetaDir, "packages")); !os.IsNotExist(err) {
		t.Errorf("expected .jiri_root/packages not to be created on index hit, got err=%v", err)
	}
	destDir := dest.AbsDir(root)
	clang := filepath.Join(dest.RelPath, "bin", "clang")
	if ari := xattrs[clang+"#"+CasfsARISizeXattr]; !strings.HasPrefix(ari, "rbe:") {
		t.Errorf("bin/clang %s = %q, want an rbe: stub descriptor", CasfsARISizeXattr, ari)
	}
	if fi, err := os.Stat(filepath.Join(destDir, "bin", "clang")); err != nil || fi.Size() != 0 || fi.Mode()&0o111 == 0 {
		t.Errorf("bin/clang = %v, %v; want an empty executable stub", fi, err)
	}
	if target, err := os.Readlink(filepath.Join(destDir, "bin", "clang++")); err != nil || target != "clang" {
		t.Errorf("bin/clang++ -> %q, %v; want clang", target, err)
	}
	if _, ok := xattrs[filepath.Join(dest.RelPath, ".versions", "clang.cipd_version")+"#"+CasfsARISizeXattr]; !ok {
		t.Errorf(".versions/clang.cipd_version was not materialized")
	}
	if !dest.Stamp(root).MatchesDestinationMode(dest, true) {
		t.Errorf("destination stamp does not match virtualized=true after an index hit")
	}
}

func TestEnsureDestinationViaRBE_IndexMissFallsBackToPlainCIPD(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		client *fakeIndexRBEClient
	}{
		{
			name: "404_not_found",
			client: &fakeIndexRBEClient{
				index: func(context.Context, PackageCacheInstance) (*RBETree, error) { return nil, nil },
			},
		},
		{
			name: "index_error",
			client: &fakeIndexRBEClient{
				index: func(context.Context, PackageCacheInstance) (*RBETree, error) { return nil, errors.New("HTTP 503") },
			},
		},
		{
			name: "missing_cas_blob",
			client: &fakeIndexRBEClient{
				cas:   map[RBEDigest]bool{},
				index: func(context.Context, PackageCacheInstance) (*RBETree, error) { return makeTestTree(""), nil },
			},
		},
		{
			name: "rbe_instance_mismatch",
			client: func() *fakeIndexRBEClient {
				tree := makeTestTree("projects/other-rbe/instances/default")
				return &fakeIndexRBEClient{
					instanceName: "projects/test-rbe/instances/default",
					cas:          casWith(tree),
					index:        func(context.Context, PackageCacheInstance) (*RBETree, error) { return tree, nil },
				}
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dest := WorkspaceDestination{
				RelPath:   filepath.Join("prebuilt", "third_party", "clang", "linux-x64"),
				Instances: []PackageCacheInstance{testInst},
			}
			fetches := 0
			fetcher := func(_ context.Context, _ PackageCacheInstance, dir string, _ uint) error {
				fetches++
				if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(dir, "bin", "clang"), []byte("physical-clang-bytes"), 0o755)
			}
			xattrCalled := false
			failOnXattr := func(string, string, []byte) error {
				xattrCalled = true
				return errors.New("xattr must not be called on plain CIPD fallback")
			}

			hits, misses, err := EnsureDestinationViaRBE(context.Background(), root, dest, tc.client, fetcher, failOnXattr, 5)
			if err != nil {
				t.Fatalf("EnsureDestinationViaRBE: %v", err)
			}
			if hits != 0 || misses != 1 || fetches != 1 {
				t.Errorf("hits=%d misses=%d fetches=%d; want 0, 1, 1", hits, misses, fetches)
			}
			if xattrCalled {
				t.Errorf("setXattr was unexpectedly called on CIPD fallback")
			}
			gotBytes, err := os.ReadFile(filepath.Join(dest.AbsDir(root), "bin", "clang"))
			if err != nil || string(gotBytes) != "physical-clang-bytes" {
				t.Errorf("bin/clang = %q (err=%v), want physical-clang-bytes", string(gotBytes), err)
			}
			if !dest.Stamp(root).MatchesDestinationMode(dest, false) {
				t.Errorf("expected physical stamp (Virtualized=false) after CIPD fallback")
			}
			if dest.Stamp(root).MatchesDestinationMode(dest, true) {
				t.Errorf("expected stamp not to match Virtualized=true after CIPD fallback")
			}

			// Warm second call on the same unindexed pin must reuse cached physical destination without re-fetching.
			hits2, misses2, err := EnsureDestinationViaRBE(context.Background(), root, dest, tc.client, fetcher, failOnXattr, 5)
			if err != nil {
				t.Fatalf("second EnsureDestinationViaRBE: %v", err)
			}
			if hits2 != 0 || misses2 != 1 || fetches != 1 {
				t.Errorf("second call: hits=%d misses=%d fetches=%d; want 0, 1, 1 (no re-download)", hits2, misses2, fetches)
			}
		})
	}
}

func TestEnsureDestinationViaRBE_MultiInstancePartialMissFallsBackAllOrNothing(t *testing.T) {
	t.Parallel()

	instHit := PackageCacheInstance{Name: "fuchsia/tools/layer_a", Version: "v1", InstanceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	instMiss := PackageCacheInstance{Name: "fuchsia/tools/layer_b", Version: "v1", InstanceID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}

	hitTree := &RBETree{
		Root: RBEDirectory{
			Files: []RBEFileNode{{Name: "a.txt", Digest: DigestBytes([]byte("from-a"))}},
		},
	}
	c := &fakeIndexRBEClient{
		cas: casWith(hitTree),
		index: func(_ context.Context, inst PackageCacheInstance) (*RBETree, error) {
			if inst.InstanceID == instHit.InstanceID {
				return hitTree, nil
			}
			return nil, nil
		},
	}

	root := t.TempDir()
	dest := WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", "layered"),
		Instances: []PackageCacheInstance{instHit, instMiss},
	}

	var fetched []string
	fetcher := func(_ context.Context, inst PackageCacheInstance, dir string, _ uint) error {
		fetched = append(fetched, inst.InstanceID)
		if inst.InstanceID == instHit.InstanceID {
			return os.WriteFile(filepath.Join(dir, "a.txt"), []byte("from-a-physical"), 0o644)
		}
		return os.WriteFile(filepath.Join(dir, "b.txt"), []byte("from-b-physical"), 0o644)
	}
	failOnXattr := func(string, string, []byte) error {
		return errors.New("setXattr must not be called when destination falls back to plain CIPD")
	}

	hits, misses, err := EnsureDestinationViaRBE(context.Background(), root, dest, c, fetcher, failOnXattr, 5)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE: %v", err)
	}
	if hits != 1 || misses != 1 {
		t.Errorf("hits=%d misses=%d; want 1, 1", hits, misses)
	}
	if len(fetched) != 2 {
		t.Errorf("expected both instances to be fetched physically on partial miss, got %v", fetched)
	}
	for rel, want := range map[string]string{"a.txt": "from-a-physical", "b.txt": "from-b-physical"} {
		got, err := os.ReadFile(filepath.Join(dest.AbsDir(root), rel))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q (err=%v), want %q", rel, string(got), err, want)
		}
	}
	if !dest.Stamp(root).MatchesDestinationMode(dest, false) {
		t.Errorf("expected Virtualized=false stamp after partial-miss all-or-nothing fallback")
	}
}

func TestPrebuiltTreeIndex_RejectsTraversalInstanceNames(t *testing.T) {
	t.Parallel()
	gcs := &fakeGCS{objects: map[string][]byte{}}
	idx := newTestIndex(t, gcs)
	ctx := context.Background()
	for _, bad := range []PackageCacheInstance{
		{Name: "../escape", InstanceID: testInst.InstanceID},
		{Name: "/abs/pkg", InstanceID: testInst.InstanceID},
		{Name: "a/../b", InstanceID: testInst.InstanceID},
		{Name: "a/b", InstanceID: ".."},
		{Name: "a/b", InstanceID: "x/y"},
	} {
		if _, err := idx.Resolve(ctx, bad); err == nil {
			t.Errorf("Resolve(%+v) succeeded, want invalid package instance error", bad)
		}
	}
	if len(gcs.requests) != 0 {
		t.Errorf("invalid instance names issued GCS requests: %q", gcs.requests)
	}
}

func TestNewRBEClientForCheckout_PrebuiltTreeIndex(t *testing.T) {
	t.Parallel()
	want := makeTestTree("")
	gcs := &fakeGCS{objects: map[string][]byte{testObject(testInst): want.MarshalJSONBytes()}}
	srv := httptest.NewServer(gcs)
	t.Cleanup(srv.Close)

	abfsDir, err := os.MkdirTemp("", "jiri-idx-cm-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abfsDir) })
	ln, err := net.Listen("unix", filepath.Join(abfsDir, "http.socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	cmMux := http.NewServeMux()
	cmMux.HandleFunc("/read-config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CachemanConfig{
			RBEInstance: "projects/p/instances/default",
			RBERemote:   "rbe.example:443",
			CacheDir:    abfsDir,
		})
	})
	cmSrv := &http.Server{Handler: cmMux}
	go func() { _ = cmSrv.Serve(ln) }()
	t.Cleanup(func() { _ = cmSrv.Close() })

	// Unconfigured index fails.
	if _, err := NewRBEClientForCheckout(&jiri.Checkout{ABFSCacheDir: abfsDir}); err == nil {
		t.Errorf("NewRBEClientForCheckout(empty PrebuiltTreeIndex) succeeded, want error")
	}

	// Valid index wired through LiveRBEClient.ResolvePrebuiltTree.
	withIdx := jiri.Checkout{
		ABFSCacheDir:      abfsDir,
		PrebuiltTreeIndex: "gs://test-bucket/tbi/prebuilt",
	}
	c, err := NewRBEClientForCheckout(&withIdx)
	if err != nil {
		t.Fatalf("with index: %v", err)
	}
	live := c.(*LiveRBEClient)
	if live.InstanceName() != "projects/p/instances/default" || live.BaseURL() != "https://rbe.example:443" {
		t.Errorf("auto-discovered (%q, %q), want (projects/p/instances/default, https://rbe.example:443)", live.InstanceName(), live.BaseURL())
	}
	live.prebuiltIndex.endpoint = srv.URL
	live.prebuiltIndex.httpClient = srv.Client()
	live.prebuiltIndex.retryBaseDelay = time.Millisecond
	if live.prebuiltIndex.invalidateToken == nil {
		t.Fatalf("NewRBEClientForCheckout did not wire invalidateToken on prebuiltIndex")
	}
	live.prebuiltIndex.tokenSource = func(context.Context) (string, error) { return "tok", nil }
	got, err := live.ResolvePrebuiltTree(context.Background(), testInst)
	if err != nil || cmp.Diff(want, got) != "" {
		t.Errorf("ResolvePrebuiltTree = %v, %v; want %v", got, err, want)
	}

	// Invalid index URL rejected.
	bad := withIdx
	bad.PrebuiltTreeIndex = "https://not-gs/prefix"
	if _, err := NewRBEClientForCheckout(&bad); err == nil {
		t.Errorf("NewRBEClientForCheckout(bad URL) succeeded, want error")
	}

	// Worktree config inherits parent PrebuiltTreeIndex and ABFSCacheDir.
	parentDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parentDir, jiri.RootMetaDir), 0o755); err != nil {
		t.Fatal(err)
	}
	parentCfg := &jiri.Config{
		ABFSCacheDir:      abfsDir,
		PrebuiltTreeIndex: "gs://test-bucket/tbi/prebuilt",
	}
	if err := parentCfg.Write(filepath.Join(parentDir, jiri.RootMetaDir, jiri.ConfigFile)); err != nil {
		t.Fatal(err)
	}
	var childCfg jiri.Config
	childCfg.InheritParentPrebuilt(parentDir)
	if childCfg.PrebuiltTreeIndex != parentCfg.PrebuiltTreeIndex || childCfg.ABFSCacheDir != parentCfg.ABFSCacheDir {
		t.Errorf("InheritParentPrebuilt = (%q, %q), want (%q, %q)", childCfg.PrebuiltTreeIndex, childCfg.ABFSCacheDir, parentCfg.PrebuiltTreeIndex, parentCfg.ABFSCacheDir)
	}
}

func TestPrebuiltTreeIndex_RetriesTransientAnd401TokenRefresh(t *testing.T) {
	t.Parallel()
	want := makeTestTree("")
	payload := want.MarshalJSONBytes()
	ctx := context.Background()

	t.Run("transient 429 and 5xx retry succeeds", func(t *testing.T) {
		t.Parallel()
		statuses := []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusInternalServerError}
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls < len(statuses) {
				code := statuses[calls]
				calls++
				http.Error(w, "transient", code)
				return
			}
			calls++
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)
		idx, err := NewPrebuiltTreeIndex("gs://test-bucket/tbi/prebuilt", srv.URL, srv.Client(), nil)
		if err != nil {
			t.Fatal(err)
		}
		idx.retryBaseDelay = time.Millisecond
		got, err := idx.Resolve(ctx, testInst)
		if err != nil || cmp.Diff(want, got) != "" {
			t.Fatalf("Resolve = (%v, %v), want (%v, nil)", got, err, want)
		}
		if calls != len(statuses)+1 {
			t.Errorf("calls = %d, want %d", calls, len(statuses)+1)
		}
	})

	t.Run("persistent 503 caps retries and 403 does not retry", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			code      int
			wantCalls int
		}{
			{http.StatusServiceUnavailable, 1 + rbeMaxTransientRetries},
			{http.StatusForbidden, 1},
		} {
			var calls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				http.Error(w, "err", tc.code)
			}))
			t.Cleanup(srv.Close)
			idx, err := NewPrebuiltTreeIndex("gs://test-bucket/tbi/prebuilt", srv.URL, srv.Client(), nil)
			if err != nil {
				t.Fatal(err)
			}
			idx.retryBaseDelay = time.Millisecond
			if _, err := idx.Resolve(ctx, testInst); err == nil {
				t.Errorf("HTTP %d succeeded, want error", tc.code)
			}
			if calls != tc.wantCalls {
				t.Errorf("HTTP %d calls = %d, want %d", tc.code, calls, tc.wantCalls)
			}
		}
	})

	t.Run("401 invalidates stale token and retries once", func(t *testing.T) {
		t.Parallel()
		var calls int
		var auths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			auths = append(auths, r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") == "Bearer stale-tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)
		curTok := "stale-tok"
		var invalidated []string
		idx, err := NewPrebuiltTreeIndex("gs://test-bucket/tbi/prebuilt", srv.URL, srv.Client(), func(context.Context) (string, error) {
			return curTok, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		idx.retryBaseDelay = time.Millisecond
		idx.invalidateToken = func(failed string) {
			invalidated = append(invalidated, failed)
			curTok = "fresh-tok"
		}
		got, err := idx.Resolve(ctx, testInst)
		if err != nil || cmp.Diff(want, got) != "" {
			t.Fatalf("Resolve = (%v, %v), want (%v, nil)", got, err, want)
		}
		if calls != 2 || len(invalidated) != 1 || invalidated[0] != "stale-tok" {
			t.Errorf("calls=%d invalidated=%v auths=%v; want 2 calls invalidating stale-tok", calls, invalidated, auths)
		}
	})

	t.Run("persistent 401 retries only once", func(t *testing.T) {
		t.Parallel()
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		idx, err := NewPrebuiltTreeIndex("gs://test-bucket/tbi/prebuilt", srv.URL, srv.Client(), func(context.Context) (string, error) {
			return "bad-tok", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		idx.retryBaseDelay = time.Millisecond
		idx.invalidateToken = func(string) {}
		if _, err := idx.Resolve(ctx, testInst); err == nil {
			t.Fatal("persistent 401 succeeded, want error")
		}
		if calls != 2 {
			t.Errorf("persistent 401 calls = %d, want 2", calls)
		}
	})
}
