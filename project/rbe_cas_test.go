// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/jiritest/xtest"
	"go.fuchsia.dev/jiri/project"
)

func init() {
	project.SetAllowNonCasfsXattrFallbackForTest(true)
}

type mockRBECasfsEnv struct {
	rbeServiceURL string
	abfsCacheDir  string
	gcsEndpoint   string
	indexURL      string
	client        *project.LiveRBEClient
	addIndexEntry func(pkgName, instID string, tree *project.RBETree)
	addCASDigest  func(project.RBEDigest)
	evictBlob     func(project.RBEDigest)
}

func startMockRBECasfsEnv(t *testing.T) *mockRBECasfsEnv {
	t.Helper()

	abfsCacheDir, err := os.MkdirTemp("", "jiri-cm-env-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abfsCacheDir) })

	var mu sync.Mutex
	casStore := make(map[project.RBEDigest]bool)
	gcsObjects := make(map[string][]byte)

	httpSockPath := filepath.Join(abfsCacheDir, "http.socket")
	httpLn, err := net.Listen("unix", httpSockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpLn.Close() })

	var rbeSrv *httptest.Server
	cmMux := http.NewServeMux()
	cmMux.HandleFunc("/read-config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(project.CachemanConfig{
			RBEInstance: "projects/test-rbe/instances/default",
			RBERemote:   rbeSrv.URL,
			CacheDir:    abfsCacheDir,
		})
	})
	cmSrv := &http.Server{Handler: cmMux}
	go func() { _ = cmSrv.Serve(httpLn) }()
	t.Cleanup(func() { _ = cmSrv.Close() })

	readGRPCFrames := func(r io.Reader) ([][]byte, error) {
		var frames [][]byte
		for {
			var hdr [5]byte
			_, err := io.ReadFull(r, hdr[:])
			if err == io.EOF {
				return frames, nil
			}
			if err != nil {
				return nil, err
			}
			length := binary.BigEndian.Uint32(hdr[1:5])
			msg := make([]byte, length)
			if _, err := io.ReadFull(r, msg); err != nil {
				return nil, err
			}
			frames = append(frames, msg)
		}
	}
	writeGRPCFrame := func(w io.Writer, msg []byte) {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[1:5], uint32(len(msg)))
		_, _ = w.Write(hdr[:])
		_, _ = w.Write(msg)
	}

	rbeMux := http.NewServeMux()
	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) != 1 {
			http.Error(w, "bad grpc frame", http.StatusBadRequest)
			return
		}
		reqDigests, err := project.UnmarshalFindMissingBlobsRequest(frames[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var missing []project.RBEDigest
		mu.Lock()
		for _, d := range reqDigests {
			if !casStore[d] {
				missing = append(missing, d)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalFindMissingBlobsResponse(missing))
	})

	rbeSrv = httptest.NewServer(rbeMux)
	t.Cleanup(rbeSrv.Close)

	gcsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/storage/v1/b/")
		bucket, object, _ := strings.Cut(rest, "/o/")
		if !ok || r.URL.Query().Get("alt") != "media" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		data, found := gcsObjects[bucket+"/"+object]
		mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(gcsSrv.Close)

	const indexURL = "gs://test-bucket/tbi/prebuilt"
	idx, err := project.NewPrebuiltTreeIndex(indexURL, gcsSrv.URL, gcsSrv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}

	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName:      "projects/test-rbe/instances/default",
		ServiceAddr:       rbeSrv.URL,
		ABFSCacheDir:      abfsCacheDir,
		PrebuiltTreeIndex: idx,
		HTTPClient:        rbeSrv.Client(),
	})

	return &mockRBECasfsEnv{
		rbeServiceURL: rbeSrv.URL,
		abfsCacheDir:  abfsCacheDir,
		gcsEndpoint:   gcsSrv.URL,
		indexURL:      indexURL,
		client:        client,
		addIndexEntry: func(pkgName, instID string, tree *project.RBETree) {
			mu.Lock()
			defer mu.Unlock()
			obj := "test-bucket/tbi/prebuilt/" + pkgName + "/" + instID + ".json"
			gcsObjects[obj] = tree.MarshalJSONBytes()
			for _, d := range tree.FileDigests() {
				casStore[d] = true
			}
		},
		addCASDigest: func(d project.RBEDigest) {
			mu.Lock()
			casStore[d] = true
			mu.Unlock()
		},
		evictBlob: func(d project.RBEDigest) {
			mu.Lock()
			delete(casStore, d)
			mu.Unlock()
		},
	}
}

func TestRBETree_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	subDir := project.RBEDirectory{
		Name: "bin",
		Files: []project.RBEFileNode{
			{
				Name:         "clang-19",
				Digest:       project.RBEDigest{Hash: "1111111111111111111111111111111111111111111111111111111111111111", SizeBytes: 4096},
				IsExecutable: true,
			},
		},
		Symlinks: []project.RBESymlinkNode{
			{
				Name:   "clang",
				Target: "clang-19",
			},
		},
	}

	origTree := &project.RBETree{
		RBEInstance: "projects/test-rbe/instances/default",
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{
				{
					Name:         "README.md",
					Digest:       project.RBEDigest{Hash: "2222222222222222222222222222222222222222222222222222222222222222", SizeBytes: 128},
					IsExecutable: false,
				},
			},
			Directories: []project.RBEDirectory{subDir},
		},
	}

	treeBytes := origTree.MarshalJSONBytes()
	decodedTree, err := project.UnmarshalRBETree(treeBytes)
	if err != nil {
		t.Fatalf("UnmarshalRBETree failed: %v", err)
	}
	if diff := cmp.Diff(origTree, decodedTree); diff != "" {
		t.Errorf("RBETree round-trip diff (-want +got):\n%s", diff)
	}

	// Legacy JSON omitting rbe_instance also decodes cleanly.
	legacyJSON := `{"root":{"files":[{"name":"README.md","digest":{"Hash":"2222222222222222222222222222222222222222222222222222222222222222","SizeBytes":128}}]}}`
	legacyTree, err := project.UnmarshalRBETree([]byte(legacyJSON))
	if err != nil {
		t.Fatalf("UnmarshalRBETree(legacy) failed: %v", err)
	}
	if legacyTree.RBEInstance != "" || len(legacyTree.Root.Files) != 1 {
		t.Errorf("unexpected legacy tree: %+v", legacyTree)
	}
}

func TestEnsureDestinationViaRBE_IndexHitAndTTLRefresh(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/clang/linux-amd64",
		Version:    "git_revision:clang1",
		InstanceID: "iid-clang-ttl-0000000000000000000000000001",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/clang/linux-x64",
		Instances: []project.PackageCacheInstance{inst},
	}
	clangBytes := []byte("clang-binary-bytes")
	clangDigest := project.DigestBytes(clangBytes)
	mockEnv.addIndexEntry(inst.Name, inst.InstanceID, &project.RBETree{
		RBEInstance: "projects/test-rbe/instances/default",
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name: "bin",
				Files: []project.RBEFileNode{{
					Name:         "clang",
					Digest:       clangDigest,
					IsExecutable: true,
				}},
			}},
		},
	})

	noopXattr := func(string, string, []byte) error { return nil }
	failFetcher := func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
		return errors.New("CIPD must not be fetched on index hit")
	}

	// 1. Cold virtual materialization via prebuilt tree index.
	hits, misses, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, failFetcher, noopXattr, 5)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE(cold hit) failed: %v", err)
	}
	if hits != 1 || misses != 0 {
		t.Errorf("cold hit: hits=%d misses=%d, want 1, 0", hits, misses)
	}
	callsAfterCold := mockEnv.client.FindMissingCalls()
	if callsAfterCold == 0 {
		t.Errorf("expected FindMissingBlobs to be called on cold hit")
	}

	// 2. Immediate warm call skips FindMissingBlobs entirely.
	hits, misses, err = project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, failFetcher, noopXattr, 5)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE(warm hit) failed: %v", err)
	}
	if hits != 0 || misses != 0 {
		t.Errorf("warm hit: hits=%d misses=%d, want 0, 0", hits, misses)
	}
	if mockEnv.client.FindMissingCalls() != callsAfterCold {
		t.Errorf("warm hit called FindMissingBlobs unexpectedly")
	}

	// 3. Backdating stamp past TTL triggers FindMissingBlobs and Touch() without wiping destDir.
	stamp := dest.Stamp(checkout.Root)
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(stamp.Path(), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	hits, misses, err = project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, failFetcher, noopXattr, 5)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE(TTL refresh) failed: %v", err)
	}
	if hits != 1 || misses != 0 {
		t.Errorf("TTL refresh: hits=%d misses=%d, want 1, 0", hits, misses)
	}
	if mockEnv.client.FindMissingCalls() <= callsAfterCold {
		t.Errorf("expected TTL refresh to invoke FindMissingBlobs")
	}
	if stamp.NeedsTTLRefresh(7*24*time.Hour, time.Now()) {
		t.Errorf("expected stamp mtime to be refreshed by Touch()")
	}

	// 4. Evicting the blob from RBE CAS and backdating stamp past TTL falls back to plain physical CIPD.
	mockEnv.evictBlob(clangDigest)
	if err := os.Chtimes(stamp.Path(), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	fetched := 0
	fallbackFetcher := func(_ context.Context, _ project.PackageCacheInstance, dir string, _ uint) error {
		fetched++
		if err := os.MkdirAll(filepath.Join(dir, "bin"), 0755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "bin", "clang"), clangBytes, 0755)
	}
	hits, misses, err = project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, fallbackFetcher, noopXattr, 5)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE(evicted fallback) failed: %v", err)
	}
	if hits != 0 || misses != 1 || fetched != 1 {
		t.Errorf("evicted fallback: hits=%d misses=%d fetched=%d, want 0, 1, 1", hits, misses, fetched)
	}
	gotPhysical, err := os.ReadFile(filepath.Join(dest.AbsDir(checkout.Root), "bin", "clang"))
	if err != nil || string(gotPhysical) != string(clangBytes) {
		t.Errorf("after eviction fallback bin/clang = %q (err=%v), want %q", string(gotPhysical), err, string(clangBytes))
	}
	if !stamp.MatchesDestinationMode(dest, false) {
		t.Errorf("expected Virtualized=false stamp after CAS eviction fallback")
	}
}

func TestEnsureDestinationViaRBE_EmptyFileEnsuresARICache(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/python/linux-amd64",
		InstanceID: "git_revision_py_empty_init",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/python/linux-x64",
		Instances: []project.PackageCacheInstance{inst},
	}
	mockEnv.addIndexEntry(inst.Name, inst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name: "lib",
				Directories: []project.RBEDirectory{{
					Name: "pkg",
					Files: []project.RBEFileNode{{
						Name:   "__init__.py",
						Digest: project.EmptyDirectoryDigest,
					}},
				}},
			}},
		},
	})

	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, nil, nil, 5); err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}

	emptyARIPath := project.ABFSARICachePath(mockEnv.abfsCacheDir, project.EmptyDirectoryDigest)
	fi, err := os.Stat(emptyARIPath)
	if err != nil {
		t.Fatalf("expected 0-byte ARI backing file at %s, got err: %v", emptyARIPath, err)
	}
	if fi.Size() != 0 || fi.Mode().Perm() != 0444 {
		t.Errorf("0-byte ARI backing file size=%d mode=%04o, want size=0 mode=0444", fi.Size(), fi.Mode().Perm())
	}

	// Warm fast-path must recreate a deleted 0-byte empty ARI file.
	if err := os.Remove(emptyARIPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, nil, nil, 5); err != nil {
		t.Fatalf("warm fast-path EnsureDestinationViaRBE failed: %v", err)
	}
	if fi, err := os.Stat(emptyARIPath); err != nil || fi.Mode().Perm() != 0444 {
		t.Errorf("expected warm fast-path to recreate 0-byte empty ARI file with mode 0444, got fi=%v err=%v", fi, err)
	}
}

func TestEnsureDestinationViaRBE_ConcurrentCallersDoNotClobberEachOther(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir

	// 1. Concurrent callers on an index miss serialize cleanly and only download from CIPD once.
	missInst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/ninja/linux-amd64",
		InstanceID: "git_revision_ninja_concurrent",
	}
	missDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/ninja/linux-x64",
		Instances: []project.PackageCacheInstance{missInst},
	}
	var fetchCalls atomic.Int32
	fetchFn := func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		fetchCalls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return os.WriteFile(filepath.Join(destDir, "ninja"), []byte("#!/bin/sh\necho ninja\n"), 0755)
	}

	const numCallers = 6
	var wg sync.WaitGroup
	errs := make([]error, numCallers)
	for i := range numCallers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, errs[idx] = project.EnsureDestinationViaRBE(ctx, checkout.Root, missDest, mockEnv.client, fetchFn, nil, 5)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Errorf("concurrent EnsureDestinationViaRBE invoked fetchInstance %d times, want 1", got)
	}

	// 2. Concurrent callers on an index hit materialize virtual stubs once without creating .jiri_root/packages.
	hitCtx := xtest.NewContext(t)
	hitCheckout := jiri.CheckoutFromContext(hitCtx)
	hitCheckout.ABFSCacheDir = mockEnv.abfsCacheDir
	hitInst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/gn/linux-amd64",
		InstanceID: "git_revision_gn_concurrent",
	}
	hitDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/gn/linux-x64",
		Instances: []project.PackageCacheInstance{hitInst},
	}
	mockEnv.addIndexEntry(hitInst.Name, hitInst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{
				Name:         "gn",
				Digest:       project.DigestBytes([]byte("gn-bin")),
				IsExecutable: true,
			}},
		},
	})
	for i := range numCallers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, errs[idx] = project.EnsureDestinationViaRBE(hitCtx, hitCheckout.Root, hitDest, mockEnv.client, nil, nil, 5)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("hit caller %d failed: %v", i, err)
		}
	}
	if _, err := os.Stat(hitCheckout.PackageCacheDir()); !os.IsNotExist(err) {
		t.Errorf("expected .jiri_root/packages not to be created on concurrent index hits, got err=%v", err)
	}
}

func TestNewRBEClientForCheckout_CachemanReadConfigAutoDiscovery(t *testing.T) {
	t.Parallel()

	mockEnv := startMockRBECasfsEnv(t)

	// 1. ReadCachemanConfig decodes RBEInstance, RBERemote, and CacheDir from <abfsCacheDir>/http.socket GET /read-config.
	cmCfg, err := project.ReadCachemanConfig(context.Background(), mockEnv.abfsCacheDir)
	if err != nil {
		t.Fatalf("ReadCachemanConfig failed: %v", err)
	}
	if cmCfg.RBEInstance != "projects/test-rbe/instances/default" {
		t.Errorf("cmCfg.RBEInstance = %q, want %q", cmCfg.RBEInstance, "projects/test-rbe/instances/default")
	}
	if cmCfg.RBERemote != mockEnv.rbeServiceURL {
		t.Errorf("cmCfg.RBERemote = %q, want %q", cmCfg.RBERemote, mockEnv.rbeServiceURL)
	}
	if cmCfg.CacheDir != mockEnv.abfsCacheDir {
		t.Errorf("cmCfg.CacheDir = %q, want %q", cmCfg.CacheDir, mockEnv.abfsCacheDir)
	}

	// 2. NewRBEClientForCheckout auto-discovers RBEInstance and RBERemote from /read-config.
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	checkout.PrebuiltTreeIndex = mockEnv.indexURL

	rbeClient, err := project.NewRBEClientForCheckout(checkout)
	if err != nil {
		t.Fatalf("NewRBEClientForCheckout failed: %v", err)
	}
	liveClient, ok := rbeClient.(*project.LiveRBEClient)
	if !ok {
		t.Fatalf("expected *project.LiveRBEClient, got %T", rbeClient)
	}
	if liveClient.InstanceName() != "projects/test-rbe/instances/default" {
		t.Errorf("liveClient.InstanceName() = %q, want %q", liveClient.InstanceName(), "projects/test-rbe/instances/default")
	}
	if liveClient.BaseURL() != strings.TrimRight(mockEnv.rbeServiceURL, "/") {
		t.Errorf("liveClient.BaseURL() = %q, want %q", liveClient.BaseURL(), strings.TrimRight(mockEnv.rbeServiceURL, "/"))
	}

	// 3. Error cases:
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{}); err == nil {
		t.Errorf("expected error when checkout is empty")
	}
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{PrebuiltTreeIndex: mockEnv.indexURL}); err == nil {
		t.Errorf("expected error when checkout.ABFSCacheDir is empty")
	}
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{PrebuiltTreeIndex: mockEnv.indexURL, ABFSCacheDir: t.TempDir()}); err == nil {
		t.Errorf("expected error when http.socket is unreachable")
	}

	emptyCfgDir, err := os.MkdirTemp("", "jiri-cm-empty-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(emptyCfgDir) })
	emptyLn, err := net.Listen("unix", filepath.Join(emptyCfgDir, "http.socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = emptyLn.Close() })
	emptyMux := http.NewServeMux()
	emptyMux.HandleFunc("/read-config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"CacheDir": "` + emptyCfgDir + `"}`))
	})
	emptySrv := &http.Server{Handler: emptyMux}
	go func() { _ = emptySrv.Serve(emptyLn) }()
	t.Cleanup(func() { _ = emptySrv.Close() })

	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{PrebuiltTreeIndex: mockEnv.indexURL, ABFSCacheDir: emptyCfgDir}); err == nil {
		t.Fatalf("expected error when /read-config has empty RBEInstance and RBERemote")
	} else if !strings.Contains(err.Error(), "RBEInstance") || !strings.Contains(err.Error(), "RBERemote") {
		t.Errorf("expected error message to mention RBEInstance and RBERemote configuration, got: %v", err)
	}
}

func TestUnmarshalRBETree_Validation(t *testing.T) {
	t.Parallel()

	validHash := "1111111111111111111111111111111111111111111111111111111111111111"
	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty_json_object", raw: `{}`},
		{name: "null_root", raw: `{"root": null}`},
		{name: "non_empty_root_name", raw: `{"root": {"name": "nonempty"}}`},
		{name: "dotdot_file_name", raw: fmt.Sprintf(`{"root": {"files": [{"name": "..", "digest": {"Hash": %q, "SizeBytes": 1}}]}}`, validHash)},
		{name: "slash_in_file_name", raw: fmt.Sprintf(`{"root": {"files": [{"name": "a/b", "digest": {"Hash": %q, "SizeBytes": 1}}]}}`, validHash)},
		{name: "backslash_in_file_name", raw: fmt.Sprintf(`{"root": {"files": [{"name": "a\\b", "digest": {"Hash": %q, "SizeBytes": 1}}]}}`, validHash)},
		{name: "cache_stamp_file_name", raw: fmt.Sprintf(`{"root": {"files": [{"name": ".jiri_cache_hash", "digest": {"Hash": %q, "SizeBytes": 1}}]}}`, validHash)},
		{name: "cipd_dir_name", raw: `{"root": {"directories": [{"name": ".cipd"}]}}`},
		{name: "absolute_symlink_target", raw: `{"root": {"symlinks": [{"name": "link", "target": "/etc/passwd"}]}}`},
		{name: "escaping_symlink_target", raw: `{"root": {"directories": [{"name": "sub", "symlinks": [{"name": "link", "target": "../../outside"}]}]}}`},
		{name: "short_digest_hash", raw: `{"root": {"files": [{"name": "a", "digest": {"Hash": "1234", "SizeBytes": 1}}]}}`},
		{name: "uppercase_digest_hash", raw: `{"root": {"files": [{"name": "a", "digest": {"Hash": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "SizeBytes": 1}}]}}`},
		{name: "negative_digest_size", raw: fmt.Sprintf(`{"root": {"files": [{"name": "a", "digest": {"Hash": %q, "SizeBytes": -1}}]}}`, validHash)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := project.UnmarshalRBETree([]byte(tc.raw)); err == nil {
				t.Errorf("expected UnmarshalRBETree(%s) to fail validation, got nil error", tc.raw)
			}
		})
	}
}

func TestMaterializeRBETreeVirtual_CompositeOverlayAndXattrOrder(t *testing.T) {
	t.Parallel()

	destDir := t.TempDir()
	d1 := project.DigestBytes([]byte("payload-1"))
	d2 := project.DigestBytes([]byte("payload-2"))

	tree1 := &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{
				{
					Name:  "other_dir",
					Files: []project.RBEFileNode{{Name: "keep.txt", Digest: d1}},
				},
				{
					Name:  "conflict_file",
					Files: []project.RBEFileNode{{Name: "nested.txt", Digest: d1}},
				},
				{
					Name:  "conflict_sym",
					Files: []project.RBEFileNode{{Name: "nested.txt", Digest: d1}},
				},
			},
			Symlinks: []project.RBESymlinkNode{
				{Name: "sub", Target: "other_dir"},
			},
		},
	}
	noopXattr := func(string, string, []byte) error { return nil }
	if err := project.MaterializeRBETreeVirtual(destDir, tree1, noopXattr); err != nil {
		t.Fatalf("MaterializeRBETreeVirtual(tree1) failed: %v", err)
	}

	tree2 := &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{
				{
					Name:  "sub",
					Files: []project.RBEFileNode{{Name: "inside.txt", Digest: d2}},
				},
			},
			Files: []project.RBEFileNode{
				{Name: "conflict_file", Digest: d2},
			},
			Symlinks: []project.RBESymlinkNode{
				{Name: "conflict_sym", Target: "conflict_file"},
			},
		},
	}
	if err := project.MaterializeRBETreeVirtual(destDir, tree2, noopXattr); err != nil {
		t.Fatalf("MaterializeRBETreeVirtual(tree2) failed: %v", err)
	}
	subInfo, err := os.Lstat(filepath.Join(destDir, "sub"))
	if err != nil || !subInfo.IsDir() || subInfo.Mode()&os.ModeSymlink != 0 {
		t.Errorf("expected destDir/sub to be replaced with a real directory, got info=%v err=%v", subInfo, err)
	}
	if _, err := os.Lstat(filepath.Join(destDir, "other_dir", "inside.txt")); err == nil {
		t.Errorf("MaterializeRBETreeVirtual followed symlink sub -> other_dir instead of replacing it")
	}

	// Verify setXattr failure removes the file before chmod +x so no 0-byte executable stub remains.
	failDest := t.TempDir()
	execTree := &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{Name: "exec_bin", Digest: d1, IsExecutable: true}},
		},
	}
	failXattr := func(path, _ string, _ []byte) error {
		fi, statErr := os.Lstat(path)
		if statErr == nil && fi.Mode()&0111 != 0 {
			t.Errorf("expected setXattr to be called before chmod +x, but file already had mode %o", fi.Mode())
		}
		return fmt.Errorf("injected xattr failure")
	}
	if err := project.MaterializeRBETreeVirtual(failDest, execTree, failXattr); err == nil {
		t.Fatalf("expected MaterializeRBETreeVirtual to fail when setXattr fails")
	}
	if _, err := os.Lstat(filepath.Join(failDest, "exec_bin")); !os.IsNotExist(err) {
		t.Errorf("expected failed virtual file exec_bin to be cleaned up, got err=%v", err)
	}
}

func TestCacheStamp_MatchesDestinationModeSkipsCasfsARIsUnmarshal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stamp := project.NewCacheStamp(dir)
	dest := project.WorkspaceDestination{
		RelPath: "prebuilt/tools/clang",
		Instances: []project.PackageCacheInstance{
			{Name: "fuchsia/third_party/clang", InstanceID: "inst-1"},
		},
	}

	rawJSON := `{
  "format_version": 2,
  "target_path": "prebuilt/tools/clang",
  "instances": [{"package": "fuchsia/third_party/clang", "instance_id": "inst-1"}],
  "virtualized": true,
  "casfs_aris": "skipped-for-match"
}`
	if err := os.WriteFile(stamp.Path(), []byte(rawJSON), 0644); err != nil {
		t.Fatal(err)
	}
	if !stamp.MatchesDestinationMode(dest, true) {
		t.Errorf("expected MatchesDestinationMode to succeed without unmarshaling casfs_aris")
	}
	if stamp.MatchesDestinationMode(dest, false) {
		t.Errorf("expected MatchesDestinationMode(virtualized=false) to return false")
	}
	if _, err := stamp.ReadData(); err == nil {
		t.Errorf("expected ReadData() to unmarshal full CacheStampData including CasfsARIs")
	}
}

func TestRBETree_ValidateChainedSymlinkEscapeAndCycle(t *testing.T) {
	t.Parallel()

	chainedEscapeTree := &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{
				{
					Name: "d1",
					Directories: []project.RBEDirectory{
						{
							Name: "d2",
							Symlinks: []project.RBESymlinkNode{
								{Name: "up", Target: "../.."},
								{Name: "escape", Target: "up/../.."},
							},
						},
					},
				},
			},
		},
	}
	if err := chainedEscapeTree.Validate(); err == nil {
		t.Errorf("expected RBETree.Validate() to reject chained symlinks escaping root")
	}

	intermediateEscapeTree := &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{
				{
					Name: "d1",
					Directories: []project.RBEDirectory{
						{
							Name: "d2",
							Symlinks: []project.RBESymlinkNode{
								{Name: "up", Target: "../.."},
							},
						},
					},
				},
			},
			Symlinks: []project.RBESymlinkNode{
				{Name: "sub_link", Target: "d1/d2"},
				{Name: "root_escape", Target: "sub_link/up/.."},
			},
		},
	}
	if err := intermediateEscapeTree.Validate(); err == nil {
		t.Errorf("expected RBETree.Validate() to reject intermediate directory symlink chain escaping root")
	}

	cycleTree := &project.RBETree{
		Root: project.RBEDirectory{
			Symlinks: []project.RBESymlinkNode{
				{Name: "a", Target: "b"},
				{Name: "b", Target: "a"},
			},
		},
	}
	if err := cycleTree.Validate(); err == nil {
		t.Errorf("expected RBETree.Validate() to reject symlink cycle (a -> b -> a)")
	}
}

type faultInjectingRBEClient struct {
	project.RBEClient
	failFindMissing bool
}

func (f *faultInjectingRBEClient) FindMissingBlobs(ctx context.Context, digests []project.RBEDigest) ([]project.RBEDigest, error) {
	if f.failFindMissing {
		return nil, errors.New("injected FindMissingBlobs transport error")
	}
	return f.RBEClient.FindMissingBlobs(ctx, digests)
}

func TestEnsureDestinationViaRBE_TransportErrorDoesNotWipeDest(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	mockEnv := startMockRBECasfsEnv(t)
	wsRoot := t.TempDir()

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/ro_pkg/linux-amd64",
		Version:    "version:1",
		InstanceID: "iid-ro-pkg-00000000000000000000000000001",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/ro_pkg",
		Instances: []project.PackageCacheInstance{inst},
	}
	mockEnv.addIndexEntry(inst.Name, inst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name: "ro_subdir",
				Files: []project.RBEFileNode{{
					Name:   "lib.a",
					Digest: project.DigestBytes([]byte("archive-bytes")),
				}},
			}},
		},
	})

	noopXattr := func(string, string, []byte) error { return nil }
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}

	// 1. Backdate stamp to trigger 7-day TTL refresh and inject a transport error in FindMissingBlobs.
	// EnsureDestinationViaRBE must return the transport error and NOT wipe destDir or fall back to CIPD.
	stamp := dest.Stamp(wsRoot)
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(stamp.Path(), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	faultClient := &faultInjectingRBEClient{
		RBEClient:       mockEnv.client,
		failFindMissing: true,
	}
	cipdCalled := false
	_, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, faultClient, func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
		cipdCalled = true
		return fmt.Errorf("unexpected CIPD fallback on transport error")
	}, noopXattr, 5)
	if err == nil {
		t.Fatalf("expected EnsureDestinationViaRBE to return transport error from FindMissingBlobs during TTL refresh")
	}
	if cipdCalled {
		t.Errorf("expected EnsureDestinationViaRBE not to fall back to CIPD on FindMissingBlobs transport error")
	}
	if _, statErr := os.Lstat(filepath.Join(wsRoot, dest.RelPath, "ro_subdir", "lib.a")); statErr != nil {
		t.Errorf("expected existing destination files to remain intact on transport error, got %v", statErr)
	}

	// 2. Roll to unindexed version 2 where CIPD fails offline: existing version 1 files on disk must NOT be wiped.
	destV2 := project.WorkspaceDestination{
		RelPath: "prebuilt/third_party/ro_pkg",
		Instances: []project.PackageCacheInstance{{
			Name:       inst.Name,
			Version:    "version:2",
			InstanceID: "iid-ro-pkg-00000000000000000000000000002",
		}},
	}
	_, _, err = project.EnsureDestinationViaRBE(ctx, wsRoot, destV2, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
		return fmt.Errorf("offline: CIPD unreachable")
	}, noopXattr, 5)
	if err == nil {
		t.Fatalf("expected EnsureDestinationViaRBE(destV2) to fail when offline")
	}
	if _, statErr := os.Lstat(filepath.Join(wsRoot, dest.RelPath, "ro_subdir", "lib.a")); statErr != nil {
		t.Errorf("expected existing destination directory not to be wiped when version roll fetch fails, got %v", statErr)
	}
}

func TestEnsureDestinationViaRBE_ParentRematerializationPreservesChildAndPrunesStaleCasfsARIs(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	mockEnv := startMockRBECasfsEnv(t)
	wsRoot := t.TempDir()
	noopXattr := func(string, string, []byte) error { return nil }

	parentV1Inst := project.PackageCacheInstance{Name: "fuchsia/parent", InstanceID: "iid-parent-v1-00000000000000000000000001"}
	parentV2Inst := project.PackageCacheInstance{Name: "fuchsia/parent", InstanceID: "iid-parent-v2-00000000000000000000000002"}
	childInst := project.PackageCacheInstance{Name: "fuchsia/child", InstanceID: "iid-child-v1-000000000000000000000000001"}
	mockEnv.addIndexEntry(parentV1Inst.Name, parentV1Inst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{Files: []project.RBEFileNode{{Name: "file.txt", Digest: project.DigestBytes([]byte("p1"))}}},
	})
	mockEnv.addIndexEntry(parentV2Inst.Name, parentV2Inst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{Files: []project.RBEFileNode{{Name: "file.txt", Digest: project.DigestBytes([]byte("p2"))}}},
	})
	mockEnv.addIndexEntry(childInst.Name, childInst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{Files: []project.RBEFileNode{{Name: "file.txt", Digest: project.DigestBytes([]byte("c1"))}}},
	})

	parentDestV1 := project.WorkspaceDestination{RelPath: "prebuilt/parent", Instances: []project.PackageCacheInstance{parentV1Inst}}
	childDest := project.WorkspaceDestination{RelPath: "prebuilt/parent/child", Instances: []project.PackageCacheInstance{childInst}}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, parentDestV1, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatal(err)
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, childDest, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatal(err)
	}

	// Re-materialize only parentDest (rolling to v2). prebuilt/parent/child must remain intact!
	parentDestV2 := project.WorkspaceDestination{RelPath: "prebuilt/parent", Instances: []project.PackageCacheInstance{parentV2Inst}}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, parentDestV2, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wsRoot, "prebuilt", "parent", "child", "file.txt")); err != nil {
		t.Errorf("expected nested child destination file to survive parent re-materialization, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(wsRoot, "prebuilt", "parent", "child", project.CacheStampFileName)); err != nil {
		t.Errorf("expected nested child destination stamp to survive parent re-materialization, got %v", err)
	}

	// Composite destination where Package 1 creates regular file "entry" and Package 2 overwrites "entry" with a symlink.
	comp1 := project.PackageCacheInstance{Name: "fuchsia/comp1", InstanceID: "iid-comp1-000000000000000000000000000001"}
	comp2 := project.PackageCacheInstance{Name: "fuchsia/comp2", InstanceID: "iid-comp2-000000000000000000000000000002"}
	mockEnv.addIndexEntry(comp1.Name, comp1.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{Files: []project.RBEFileNode{{Name: "entry", Digest: project.DigestBytes([]byte("pkg1-file"))}}},
	})
	mockEnv.addIndexEntry(comp2.Name, comp2.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Files:    []project.RBEFileNode{{Name: "real_target", Digest: project.DigestBytes([]byte("pkg2-target"))}},
			Symlinks: []project.RBESymlinkNode{{Name: "entry", Target: "real_target"}},
		},
	})
	compDest := project.WorkspaceDestination{
		RelPath:   "prebuilt/composite",
		Instances: []project.PackageCacheInstance{comp1, comp2},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, compDest, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatalf("EnsureDestinationViaRBE(compDest) failed: %v", err)
	}
	stampData, err := compDest.Stamp(wsRoot).ReadData()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := stampData.CasfsARIs["entry"]; exists {
		t.Errorf("expected overwritten symlink 'entry' to be pruned from casfs_aris, got %v", stampData.CasfsARIs)
	}
	if _, exists := stampData.CasfsARIs["real_target"]; !exists {
		t.Errorf("expected 'real_target' in casfs_aris, got %v", stampData.CasfsARIs)
	}

	// Composite destination where Package 1 has directory "dir_to_file/old" and Package 2 replaces "dir_to_file" with a regular file.
	cDir := project.PackageCacheInstance{Name: "fuchsia/c_dir", InstanceID: "iid-c-dir-0000000000000000000000000000001"}
	cFile := project.PackageCacheInstance{Name: "fuchsia/c_file", InstanceID: "iid-c-file-000000000000000000000000000002"}
	mockEnv.addIndexEntry(cDir.Name, cDir.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name:  "dir_to_file",
				Files: []project.RBEFileNode{{Name: "old", Digest: project.DigestBytes([]byte("old"))}},
			}},
		},
	})
	mockEnv.addIndexEntry(cFile.Name, cFile.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{Name: "dir_to_file", Digest: project.DigestBytes([]byte("new-file"))}},
		},
	})
	compDirToFile := project.WorkspaceDestination{
		RelPath:   "prebuilt/comp_dir_to_file",
		Instances: []project.PackageCacheInstance{cDir, cFile},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, compDirToFile, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatal(err)
	}
	compStamp, err := compDirToFile.Stamp(wsRoot).ReadData()
	if err != nil {
		t.Fatal(err)
	}
	if _, hasOld := compStamp.CasfsARIs[filepath.Join("dir_to_file", "old")]; hasOld {
		t.Errorf("expected overwritten 'dir_to_file/old' to be pruned from CasfsARIs, got %v", compStamp.CasfsARIs)
	}
	if _, hasNew := compStamp.CasfsARIs["dir_to_file"]; !hasNew {
		t.Errorf("expected 'dir_to_file' file ARI to be retained in CasfsARIs, got %v", compStamp.CasfsARIs)
	}

	// Preserved nested child destination must not have its permissions mutated when parent has a colliding file name.
	childCollideInst := project.PackageCacheInstance{Name: "fuchsia/child_collide", InstanceID: "iid-child-collide-00000000000000000000001"}
	parentCollideInst := project.PackageCacheInstance{Name: "fuchsia/parent_collide", InstanceID: "iid-parent-collide-0000000000000000000001"}
	mockEnv.addIndexEntry(childCollideInst.Name, childCollideInst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name:  "ro_inside_child",
				Files: []project.RBEFileNode{{Name: "keep.txt", Digest: project.DigestBytes([]byte("keep"))}},
			}},
		},
	})
	mockEnv.addIndexEntry(parentCollideInst.Name, parentCollideInst.InstanceID, &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{Name: "child", Digest: project.DigestBytes([]byte("collide"))}},
		},
	})
	parentCollideDest := project.WorkspaceDestination{RelPath: "prebuilt/parent_collide", Instances: []project.PackageCacheInstance{parentCollideInst}}
	childCollideDest := project.WorkspaceDestination{RelPath: "prebuilt/parent_collide/child", Instances: []project.PackageCacheInstance{childCollideInst}}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, childCollideDest, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatal(err)
	}
	childRoDir := filepath.Join(wsRoot, "prebuilt", "parent_collide", "child", "ro_inside_child")
	if err := os.Chmod(childRoDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(childRoDir, 0755) })
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, parentCollideDest, mockEnv.client, nil, noopXattr, 5); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(childRoDir); err != nil {
		t.Fatalf("expected preserved child directory %s to survive parent colliding file, got %v", childRoDir, err)
	} else if fi.Mode().Perm() != 0555 {
		t.Errorf("preserved child directory permissions were mutated: got %04o, want 0555", fi.Mode().Perm())
	}
}

func TestFetchPackages_SkipsFilterACLWhenAllDestinationsUpToDate(t *testing.T) {
	mockEnv := startMockRBECasfsEnv(t)
	restoreEndpoint := project.SetPrebuiltTreeIndexEndpointForTest(mockEnv.gcsEndpoint)
	t.Cleanup(restoreEndpoint)

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	checkout.PrebuiltTreeIndex = mockEnv.indexURL
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	checkout.PrebuiltJSON = "prebuilt.json"

	allowedInstID := "abcdef0123456789abcdef0123456789abcdef01"
	pkg := project.Package{
		Name:     "fuchsia_internal/vendor/allowed/linux-amd64",
		Version:  allowedInstID,
		Path:     "prebuilt/vendor/allowed",
		Internal: true,
	}
	pkgs := project.Packages{pkg.Key(): pkg}

	mockEnv.addIndexEntry(pkg.Name, allowedInstID, &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{
				Name:         "tool",
				Digest:       project.DigestBytes([]byte("#!/bin/sh\n")),
				IsExecutable: true,
			}},
		},
	})
	dest := project.WorkspaceDestination{
		RelPath: "prebuilt/vendor/allowed",
		Instances: []project.PackageCacheInstance{{
			Name:       pkg.Name,
			Version:    allowedInstID,
			InstanceID: allowedInstID,
		}},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, nil, nil, 5); err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}

	aclLogFile := filepath.Join(checkout.Root, "fetch_packages_acl.log")
	binDir := filepath.Join(checkout.RootMetaDir(), "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(checkout.CIPDPath())
	if err := os.WriteFile(checkout.CIPDPath(), []byte("#!/bin/sh\necho unexpected-cipd-call >> \""+aclLogFile+"\"\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Missing prebuilt.json must not take the fast-path.
	checkout.ABFSCacheDir = t.TempDir()
	_ = project.FetchPackages(ctx, pkgs, 5)
	if _, err := os.Stat(aclLogFile); os.IsNotExist(err) {
		t.Fatalf("expected FetchPackages to run FilterACL when prebuilt.json is missing")
	}
	_ = os.Remove(aclLogFile)

	// 2. prebuilt.json with internal_access=false must not take the fast-path.
	prebuiltJSONPath := filepath.Join(checkout.RootMetaDir(), checkout.PrebuiltJSON)
	if err := os.WriteFile(prebuiltJSONPath, []byte("{\n    \"internal_access\": false\n}"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = project.FetchPackages(jiri.WithRunState(ctx), pkgs, 5)
	if _, err := os.Stat(aclLogFile); os.IsNotExist(err) {
		t.Fatalf("expected FetchPackages to run FilterACL when internal_access=false")
	}
	_ = os.Remove(aclLogFile)

	// 3. prebuilt.json with internal_access=true takes the fast-path and GCs obsolete nested children.
	if err := os.WriteFile(prebuiltJSONPath, []byte("{\n    \"internal_access\": true\n}"), 0644); err != nil {
		t.Fatal(err)
	}
	obsoleteChildDir := filepath.Join(checkout.Root, "prebuilt", "vendor", "allowed", "obsolete_child")
	if err := os.Chmod(filepath.Join(checkout.Root, "prebuilt", "vendor", "allowed"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(obsoleteChildDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := project.NewCacheStamp(obsoleteChildDir).Write(project.WorkspaceDestination{
		RelPath: "prebuilt/vendor/allowed/obsolete_child",
		Instances: []project.PackageCacheInstance{{
			Name:       "fuchsia/obsolete_child",
			InstanceID: "iid-obsolete-child-0000000000000000000001",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(obsoleteChildDir, 0555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(checkout.Root, "prebuilt", "vendor", "allowed"), 0555); err != nil {
		t.Fatal(err)
	}
	if err := project.FetchPackages(ctx, pkgs, 5); err != nil {
		t.Fatalf("warm FetchPackages with internal_access=true failed: %v", err)
	}
	if _, err := os.Stat(aclLogFile); !os.IsNotExist(err) {
		logBytes, _ := os.ReadFile(aclLogFile)
		t.Fatalf("expected zero cipd calls when internal_access=true and all destinations are up-to-date, got log=%q", string(logBytes))
	}
	if _, err := os.Stat(obsoleteChildDir); !os.IsNotExist(err) {
		t.Errorf("expected garbageCollectObsoletePrebuilt to remove nested obsolete child %s, got err=%v", obsoleteChildDir, err)
	}
	if err := os.Chmod(filepath.Join(checkout.Root, "prebuilt", "vendor", "allowed"), 0755); err != nil {
		t.Fatal(err)
	}

	// Verify RunUnifiedPackageCachePipeline with prebuilt_tree_index removes legacy standalone <root>/.cipd.
	pubInstID := "1234567890abcdef1234567890abcdef12345678"
	pubPkg := project.Package{
		Name:     "fuchsia/tools/public/linux-amd64",
		Version:  pubInstID,
		Path:     "prebuilt/tools/public",
		Internal: false,
	}
	mockEnv.addIndexEntry(pubPkg.Name, pubInstID, &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{
				Name:         "pub-tool",
				Digest:       project.DigestBytes([]byte("#!/bin/sh\n")),
				IsExecutable: true,
			}},
		},
	})
	pubDest := project.WorkspaceDestination{
		RelPath: "prebuilt/tools/public",
		Instances: []project.PackageCacheInstance{{
			Name:       pubPkg.Name,
			Version:    pubInstID,
			InstanceID: pubInstID,
		}},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, pubDest, mockEnv.client, nil, nil, 5); err != nil {
		t.Fatalf("EnsureDestinationViaRBE(pubDest) failed: %v", err)
	}
	legacyCipdDir := filepath.Join(checkout.Root, ".cipd")
	if err := os.MkdirAll(legacyCipdDir, 0755); err != nil {
		t.Fatal(err)
	}
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	if err := project.RunUnifiedPackageCachePipeline(ctx, project.Packages{pubPkg.Key(): pubPkg}, 5); err != nil {
		t.Fatalf("RunUnifiedPackageCachePipeline failed: %v", err)
	}
	if _, err := os.Lstat(legacyCipdDir); !os.IsNotExist(err) {
		t.Errorf("expected RunUnifiedPackageCachePipeline to remove legacy standalone .cipd dir, got err=%v", err)
	}

	// Clearing PrebuiltTreeIndex reverts to standard CIPD (runs FilterACL instead of rbe-casfs fast path).
	checkout.PrebuiltTreeIndex = ""
	cache := project.NewPackageCache(checkout.PackageCacheDir())
	instDir := cache.InstanceDir(dest.Instances[0])
	if err := os.MkdirAll(instDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "tool"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := dest.Link(ctx, checkout.Root, cache); err != nil {
		t.Fatalf("dest.Link failed: %v", err)
	}
	_ = project.FetchPackages(jiri.WithRunState(ctx), pkgs, 5)
	if _, err := os.Stat(aclLogFile); os.IsNotExist(err) {
		t.Fatalf("expected plain CIPD checkout to execute upstream FilterACL path")
	}
}

func TestLiveRBEClient_FindMissingBlobsBatchingAndEmptyDigest(t *testing.T) {
	t.Parallel()

	var rpcCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rpcCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if len(body) < 5 {
			http.Error(w, "short frame", http.StatusBadRequest)
			return
		}
		digests, err := project.UnmarshalFindMissingBlobsRequest(body[5:])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Report the first digest of every batch as missing.
		var missing []project.RBEDigest
		if len(digests) > 0 {
			missing = append(missing, digests[0])
		}
		resp := project.MarshalFindMissingBlobsResponse(missing)
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[1:5], uint32(len(resp)))
		_, _ = w.Write(hdr[:])
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)

	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      srv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   srv.Client(),
	})

	// Empty digest alone skips network RPC entirely.
	missing, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{project.EmptyDirectoryDigest})
	if err != nil || len(missing) != 0 || rpcCalls.Load() != 0 {
		t.Fatalf("EmptyDirectoryDigest FindMissingBlobs = (%v, %v, calls=%d), want ([], nil, 0)", missing, err, rpcCalls.Load())
	}

	// 4,500 unique digests split across 2 FindMissingBlobs RPC batches (4,000 + 500).
	digests := make([]project.RBEDigest, 0, 4501)
	digests = append(digests, project.EmptyDirectoryDigest)
	for i := range 4500 {
		digests = append(digests, project.DigestBytes([]byte(fmt.Sprintf("blob-%d", i))))
	}
	missing, err = client.FindMissingBlobs(context.Background(), digests)
	if err != nil {
		t.Fatalf("FindMissingBlobs(4500) failed: %v", err)
	}
	if rpcCalls.Load() != 2 || len(missing) != 2 {
		t.Errorf("rpcCalls=%d len(missing)=%d, want 2, 2", rpcCalls.Load(), len(missing))
	}
}

func TestMaterializeRBETreeVirtual_RejectsNonCasfsWithoutFallback(t *testing.T) {
	defer project.SetAllowNonCasfsXattrFallbackForTest(false)()

	tree := &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{
				Name:         "tool",
				Digest:       project.DigestBytes([]byte("binary")),
				IsExecutable: true,
			}},
		},
	}
	if err := project.MaterializeRBETreeVirtual(t.TempDir(), tree, nil); err == nil {
		t.Fatalf("expected MaterializeRBETreeVirtual without non-casfs fallback to fail on standard filesystem")
	}
}

func TestLiveRBEClient_GRPCUnaryGuardsAndDigestValidation(t *testing.T) {
	t.Parallel()

	sampleDigest := project.DigestBytes([]byte("hello"))

	t.Run("zero_frame_response_fails", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Grpc-Status", "0")
		}))
		t.Cleanup(srv.Close)
		c := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      srv.URL,
			ABFSCacheDir: t.TempDir(),
			HTTPClient:   srv.Client(),
		})
		if _, err := c.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err == nil {
			t.Fatalf("expected FindMissingBlobs to fail on 0-frame HTTP 200 response")
		}
	})

	t.Run("multi_frame_response_fails", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Grpc-Status", "0")
			var hdr [5]byte
			_, _ = w.Write(hdr[:])
			_, _ = w.Write(hdr[:])
		}))
		t.Cleanup(srv.Close)
		c := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      srv.URL,
			ABFSCacheDir: t.TempDir(),
			HTTPClient:   srv.Client(),
		})
		if _, err := c.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err == nil {
			t.Fatalf("expected FindMissingBlobs to fail on multi-frame HTTP 200 response")
		}
	})

	t.Run("missing_grpc_status_fails", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/grpc+proto")
			var hdr [5]byte
			_, _ = w.Write(hdr[:])
		}))
		t.Cleanup(srv.Close)
		c := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      srv.URL,
			ABFSCacheDir: t.TempDir(),
			HTTPClient:   srv.Client(),
		})
		if _, err := c.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err == nil {
			t.Fatalf("expected FindMissingBlobs to fail when Grpc-Status is missing")
		}
	})

	t.Run("invalid_digest_rejected", func(t *testing.T) {
		t.Parallel()
		badDigest := project.RBEDigest{Hash: "invalid-hash", SizeBytes: -5}
		if _, err := project.UnmarshalRBEDigest(badDigest.MarshalProto()); err == nil {
			t.Errorf("expected UnmarshalRBEDigest to reject invalid digest")
		}
		c := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      "http://127.0.0.1:1",
			ABFSCacheDir: t.TempDir(),
		})
		if _, err := c.FindMissingBlobs(context.Background(), []project.RBEDigest{badDigest}); err == nil {
			t.Errorf("expected FindMissingBlobs to reject invalid digest")
		}
	})
}

func TestLiveRBEClient_ShortLivedADCTokenNotCached(t *testing.T) {
	sampleDigest := project.DigestBytes([]byte("short-lived-adc"))

	var oauthCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := oauthCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token": "short-adc-%d", "expires_in": 45}`, n)
	}))
	t.Cleanup(oauthSrv.Close)
	t.Cleanup(project.SetGoogleOAuthTokenURLForTest(oauthSrv.URL))

	adcFile := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(adcFile, []byte(`{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":"rtok"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcFile)

	rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, nil)
	adcClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      rbeSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   rbeSrv.Client(),
	})
	for range 2 {
		if _, err := adcClient.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
			t.Fatalf("adcClient.FindMissingBlobs failed: %v", err)
		}
	}
	if oauthCalls.Load() < 2 {
		t.Errorf("expected short-lived ADC token (expires_in=45s) to be refreshed on second call, oauthCalls=%d", oauthCalls.Load())
	}
	seenMu.Lock()
	gotTokens := append([]string(nil), (*seenTokens)...)
	seenMu.Unlock()
	if diff := cmp.Diff([]string{"Bearer short-adc-1", "Bearer short-adc-2"}, gotTokens); diff != "" {
		t.Errorf("Authorization headers mismatch (-want +got):\n%s", diff)
	}
}

func writeCredHelperScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cred-helper.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0755); err != nil {
		t.Fatalf("write cred helper script: %v", err)
	}
	return path
}

func newTLSAuthCaptureRBEServer(t *testing.T, onReq func(attempt int, authHdr string, w http.ResponseWriter) bool) (*httptest.Server, *[]string, *sync.Mutex) {
	t.Helper()
	var seen []string
	var mu sync.Mutex
	var attempts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(attempts.Add(1))
		authHdr := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, authHdr)
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		if onReq != nil && onReq(n, authHdr, w) {
			return
		}
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		var outHdr [5]byte
		_, _ = w.Write(outHdr[:])
	}))
	t.Cleanup(srv.Close)
	return srv, &seen, &mu
}

func TestLiveRBEClient_LUCIAuthCredentialHelper_BasicAndPrecedenceOverMetadata(t *testing.T) {
	sampleDigest := project.DigestBytes([]byte("cred-helper-basic"))

	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))

	var metaCalls atomic.Int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		metaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"vm-default-sa-token","expires_in":3600}`)
	}))
	t.Cleanup(metaSrv.Close)
	t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

	argsLog := filepath.Join(t.TempDir(), "helper.args")
	expiry := time.Now().Add(time.Hour).UTC().Format(time.UnixDate)
	helper := writeCredHelperScript(t, fmt.Sprintf(`
printf '%%s\n' "$@" > %q
cat <<'EOF'
{"token":"helper-access-token","headers":{"Authorization":"Bearer helper-access-token"},"expiry":%q}
EOF
`, argsLog, expiry))
	t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)

	rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, nil)
	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      rbeSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   rbeSrv.Client(),
	})

	if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
		t.Fatalf("FindMissingBlobs failed: %v", err)
	}

	gotArgsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("expected credential helper to be invoked and write args log: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(gotArgsBytes)), "\n")
	wantArgs := []string{"-scopes", "https://www.googleapis.com/auth/cloud-platform"}
	if diff := cmp.Diff(wantArgs, gotArgs); diff != "" {
		t.Errorf("credential helper args mismatch (-want +got):\n%s", diff)
	}

	seenMu.Lock()
	gotTokens := append([]string(nil), (*seenTokens)...)
	seenMu.Unlock()
	if diff := cmp.Diff([]string{"Bearer helper-access-token"}, gotTokens); diff != "" {
		t.Errorf("Authorization headers mismatch (-want +got):\n%s", diff)
	}
	if metaCalls.Load() != 0 {
		t.Errorf("expected GCE metadata server not to be called when LUCI_AUTH_CREDENTIAL_HELPER succeeds, got %d calls", metaCalls.Load())
	}

	t.Run("unset_uses_gce_metadata", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
		t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", "")

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"vm-default-sa-token","expires_in":3600}`)
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(project.SetGCEMetadataTokenURLForTest(srv.URL))

		rbe, gotHdrs, hdrsMu := newTLSAuthCaptureRBEServer(t, nil)
		c := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      rbe.URL,
			ABFSCacheDir: t.TempDir(),
			HTTPClient:   rbe.Client(),
		})
		if _, err := c.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
			t.Fatalf("FindMissingBlobs with GCE metadata failed: %v", err)
		}
		hdrsMu.Lock()
		got := append([]string(nil), (*gotHdrs)...)
		hdrsMu.Unlock()
		if diff := cmp.Diff([]string{"Bearer vm-default-sa-token"}, got); diff != "" {
			t.Errorf("GCE metadata Authorization header mismatch (-want +got):\n%s", diff)
		}
		if calls.Load() != 1 {
			t.Errorf("expected 1 GCE metadata call when helper is unset, got %d", calls.Load())
		}
	})
}

func TestLiveRBEClient_LUCIAuthCredentialHelper_CachingInvalidationAndNearExpiry(t *testing.T) {
	sampleDigest := project.DigestBytes([]byte("cred-helper-cache"))

	t.Run("reuse_and_invalidation_on_401_and_grpc_16", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
		metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unexpected metadata call", http.StatusInternalServerError)
		}))
		t.Cleanup(metaSrv.Close)
		t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

		stateDir := t.TempDir()
		countFile := filepath.Join(stateDir, "count")
		callsLog := filepath.Join(stateDir, "calls")
		expiry := time.Now().Add(time.Hour).UTC().Format(time.UnixDate)
		helper := writeCredHelperScript(t, fmt.Sprintf(`
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
echo "call-$n" >> %q
printf '{"token":"helper-tok-%%d","headers":{"Authorization":"Bearer helper-tok-%%d"},"expiry":%q}\n' "$n" "$n"
`, countFile, countFile, countFile, callsLog, expiry))
		t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)

		var phase atomic.Int32
		rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, func(_ int, authHdr string, w http.ResponseWriter) bool {
			switch phase.Load() {
			case 1:
				if authHdr == "Bearer helper-tok-1" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return true
				}
			case 2:
				if authHdr == "Bearer helper-tok-2" {
					w.Header().Set("Content-Type", "application/grpc+proto")
					w.Header().Set("Grpc-Status", "16")
					w.Header().Set("Grpc-Message", "token invalidated")
					return true
				}
			}
			return false
		})

		client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      rbeSrv.URL,
			ABFSCacheDir: t.TempDir(),
			HTTPClient:   rbeSrv.Client(),
		})

		for i := range 2 {
			if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
				t.Fatalf("RPC %d failed: %v", i+1, err)
			}
		}
		callBytes, err := os.ReadFile(callsLog)
		if err != nil {
			t.Fatalf("read calls log: %v", err)
		}
		if gotCalls := len(strings.Split(strings.TrimSpace(string(callBytes)), "\n")); gotCalls != 1 {
			t.Fatalf("expected helper to be executed once across 2 cached RPCs, got %d (%q)", gotCalls, string(callBytes))
		}

		phase.Store(1)
		if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
			t.Fatalf("RPC after HTTP 401 retry failed: %v", err)
		}

		phase.Store(2)
		if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
			t.Fatalf("RPC after gRPC 16 retry failed: %v", err)
		}

		callBytes, err = os.ReadFile(callsLog)
		if err != nil {
			t.Fatalf("read calls log after retries: %v", err)
		}
		if gotCalls := len(strings.Split(strings.TrimSpace(string(callBytes)), "\n")); gotCalls != 3 {
			t.Errorf("expected 3 total helper invocations after 401 and gRPC 16 invalidations, got %d (%q)", gotCalls, string(callBytes))
		}
		seenMu.Lock()
		gotTokens := append([]string(nil), (*seenTokens)...)
		seenMu.Unlock()
		wantTokens := []string{
			"Bearer helper-tok-1",
			"Bearer helper-tok-1",
			"Bearer helper-tok-1",
			"Bearer helper-tok-2",
			"Bearer helper-tok-2",
			"Bearer helper-tok-3",
		}
		if diff := cmp.Diff(wantTokens, gotTokens); diff != "" {
			t.Errorf("Authorization headers across caching/retry mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("near_expiry_triggers_refresh", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			offset time.Duration
		}{
			{name: "within_60s", offset: 30 * time.Second},
			{name: "within_5m_safety_margin", offset: 5*time.Minute + 30*time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
				metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "unexpected metadata call", http.StatusInternalServerError)
				}))
				t.Cleanup(metaSrv.Close)
				t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

				stateDir := t.TempDir()
				countFile := filepath.Join(stateDir, "count")
				expiry := time.Now().Add(tc.offset).UTC().Format(time.UnixDate)
				helper := writeCredHelperScript(t, fmt.Sprintf(`
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
printf '{"token":"near-tok-%%d","expiry":%q}\n' "$n"
`, countFile, countFile, countFile, expiry))
				t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)

				rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, nil)
				client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
					InstanceName: "projects/test/instances/default",
					BaseURL:      rbeSrv.URL,
					ABFSCacheDir: t.TempDir(),
					HTTPClient:   rbeSrv.Client(),
				})

				for i := range 2 {
					if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
						t.Fatalf("RPC %d failed: %v", i+1, err)
					}
				}
				seenMu.Lock()
				gotTokens := append([]string(nil), (*seenTokens)...)
				seenMu.Unlock()
				wantTokens := []string{"Bearer near-tok-1", "Bearer near-tok-2"}
				if diff := cmp.Diff(wantTokens, gotTokens); diff != "" {
					t.Errorf("expected near-expiry token to refresh on second RPC (-want +got):\n%s", diff)
				}
			})
		}
	})
}

func TestLiveRBEClient_LUCIAuthCredentialHelper_ExpiryFormats(t *testing.T) {
	sampleDigest := project.DigestBytes([]byte("cred-helper-expiry-formats"))

	cases := []struct {
		name   string
		expiry string
	}{
		{name: "unixdate", expiry: time.Now().Add(time.Hour).UTC().Format(time.UnixDate)},
		{name: "rfc3339", expiry: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
		{name: "empty_default_4m", expiry: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
			metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unexpected metadata call", http.StatusInternalServerError)
			}))
			t.Cleanup(metaSrv.Close)
			t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

			callsLog := filepath.Join(t.TempDir(), "calls")
			helper := writeCredHelperScript(t, fmt.Sprintf(`
echo call >> %q
printf '{"token":"fmt-token","headers":{"Authorization":"Bearer fmt-token"},"expiry":%q}\n'
`, callsLog, tc.expiry))
			t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)

			rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, nil)
			client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
				InstanceName: "projects/test/instances/default",
				BaseURL:      rbeSrv.URL,
				ABFSCacheDir: t.TempDir(),
				HTTPClient:   rbeSrv.Client(),
			})

			for i := range 2 {
				if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
					t.Fatalf("RPC %d failed: %v", i+1, err)
				}
			}
			callBytes, err := os.ReadFile(callsLog)
			if err != nil {
				t.Fatalf("read calls log: %v", err)
			}
			if gotCalls := len(strings.Split(strings.TrimSpace(string(callBytes)), "\n")); gotCalls != 1 {
				t.Errorf("expected cached token reuse (1 helper invocation), got %d", gotCalls)
			}
			seenMu.Lock()
			gotTokens := append([]string(nil), (*seenTokens)...)
			seenMu.Unlock()
			if diff := cmp.Diff([]string{"Bearer fmt-token", "Bearer fmt-token"}, gotTokens); diff != "" {
				t.Errorf("Authorization headers mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestLiveRBEClient_LUCIAuthCredentialHelper_ADCTakesPrecedence(t *testing.T) {
	sampleDigest := project.DigestBytes([]byte("cred-helper-adc-precedence"))

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"adc-token","expires_in":3600}`)
	}))
	t.Cleanup(oauthSrv.Close)
	t.Cleanup(project.SetGoogleOAuthTokenURLForTest(oauthSrv.URL))

	adcFile := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(adcFile, []byte(`{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":"rtok"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcFile)

	helperLog := filepath.Join(t.TempDir(), "helper.called")
	expiry := time.Now().Add(time.Hour).UTC().Format(time.UnixDate)
	helper := writeCredHelperScript(t, fmt.Sprintf(`
echo called >> %q
printf '{"token":"helper-token","expiry":%q}\n'
`, helperLog, expiry))
	t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)

	var metaCalls atomic.Int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		metaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"meta-token","expires_in":3600}`)
	}))
	t.Cleanup(metaSrv.Close)
	t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

	rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, nil)
	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      rbeSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   rbeSrv.Client(),
	})

	if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
		t.Fatalf("FindMissingBlobs failed: %v", err)
	}

	seenMu.Lock()
	gotTokens := append([]string(nil), (*seenTokens)...)
	seenMu.Unlock()
	if diff := cmp.Diff([]string{"Bearer adc-token"}, gotTokens); diff != "" {
		t.Errorf("expected ADC token to take precedence (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(helperLog); !os.IsNotExist(err) {
		t.Errorf("expected LUCI_AUTH_CREDENTIAL_HELPER not to be invoked when valid ADC exists")
	}
	if metaCalls.Load() != 0 {
		t.Errorf("expected GCE metadata server not to be called when valid ADC exists, got %d calls", metaCalls.Load())
	}
}

func TestLiveRBEClient_LUCIAuthCredentialHelper_FailureFallbackAndDiagnostics(t *testing.T) {
	sampleDigest := project.DigestBytes([]byte("cred-helper-failures"))

	futureExpiry := time.Now().Add(time.Hour).UTC().Format(time.UnixDate)
	pastExpiry := time.Now().Add(-2 * time.Minute).UTC().Format(time.UnixDate)

	failureCases := []struct {
		name         string
		helperBody   string
		missingBin   bool
		shortTimeout bool
	}{
		{name: "non_zero_exit", helperBody: "echo 'helper exited badly' >&2\nexit 1\n"},
		{name: "invalid_json", helperBody: "echo '{not-valid-json'\n"},
		{name: "empty_token", helperBody: fmt.Sprintf("printf '{\"token\":\"\",\"expiry\":%q}\\n'\n", futureExpiry)},
		{name: "expired_token", helperBody: fmt.Sprintf("printf '{\"token\":\"stale-tok\",\"expiry\":%q}\\n'\n", pastExpiry)},
		{name: "invalid_expiry", helperBody: "echo '{\"token\":\"tok\",\"expiry\":\"not-a-timestamp\"}'\n"},
		{name: "mismatched_auth_header", helperBody: fmt.Sprintf("printf '{\"token\":\"tok\",\"headers\":{\"Authorization\":\"Bearer other\"},\"expiry\":%q}\\n'\n", futureExpiry)},
		{name: "missing_binary", missingBin: true},
		{name: "timeout", helperBody: "exec sleep 10\n", shortTimeout: true},
	}

	for _, tc := range failureCases {
		t.Run("fallback_"+tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
			calledLog := filepath.Join(t.TempDir(), "helper.called")
			if tc.missingBin {
				t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", filepath.Join(t.TempDir(), "does-not-exist-helper"))
			} else {
				helper := writeCredHelperScript(t, fmt.Sprintf("echo called >> %q\n%s", calledLog, tc.helperBody))
				t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)
			}
			if tc.shortTimeout {
				t.Cleanup(project.SetCredHelperTimeoutForTest(50 * time.Millisecond))
			}

			var metaCalls atomic.Int32
			metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				metaCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"meta-fallback-token","expires_in":3600}`)
			}))
			t.Cleanup(metaSrv.Close)
			t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

			rbeSrv, seenTokens, seenMu := newTLSAuthCaptureRBEServer(t, nil)
			client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
				InstanceName: "projects/test/instances/default",
				BaseURL:      rbeSrv.URL,
				ABFSCacheDir: t.TempDir(),
				HTTPClient:   rbeSrv.Client(),
			})

			if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
				t.Fatalf("expected clean fallback to GCE metadata on %s, got err: %v", tc.name, err)
			}
			if !tc.missingBin {
				if _, err := os.Stat(calledLog); err != nil {
					t.Errorf("expected credential helper to be invoked before falling back (%s): %v", tc.name, err)
				}
			}
			seenMu.Lock()
			gotTokens := append([]string(nil), (*seenTokens)...)
			seenMu.Unlock()
			if diff := cmp.Diff([]string{"Bearer meta-fallback-token"}, gotTokens); diff != "" {
				t.Errorf("fallback Authorization header mismatch (-want +got):\n%s", diff)
			}
			if metaCalls.Load() != 1 {
				t.Errorf("expected 1 GCE metadata fallback call, got %d", metaCalls.Load())
			}
		})
	}

	t.Run("all_sources_fail_includes_helper_diagnostic", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
		helper := writeCredHelperScript(t, "echo 'helper boom diagnostic' >&2\nexit 2\n")
		t.Setenv("LUCI_AUTH_CREDENTIAL_HELPER", helper)
		t.Setenv("PATH", t.TempDir())

		metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "metadata unavailable", http.StatusNotFound)
		}))
		t.Cleanup(metaSrv.Close)
		t.Cleanup(project.SetGCEMetadataTokenURLForTest(metaSrv.URL))

		rbeSrv, _, _ := newTLSAuthCaptureRBEServer(t, nil)
		client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName: "projects/test/instances/default",
			BaseURL:      rbeSrv.URL,
			ABFSCacheDir: t.TempDir(),
			HTTPClient:   rbeSrv.Client(),
		})

		_, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest})
		if err == nil {
			t.Fatalf("expected error when all auth sources fail")
		}
		errStr := err.Error()
		if !strings.Contains(errStr, "LUCI_AUTH_CREDENTIAL_HELPER") || !strings.Contains(errStr, "helper boom diagnostic") {
			t.Errorf("expected final auth error to include LUCI_AUTH_CREDENTIAL_HELPER diagnostic detail, got: %q", errStr)
		}
	})
}

func TestLiveRBEClient_TransientRPCRetry(t *testing.T) {
	t.Parallel()

	sampleData := []byte("transient-retry-blob")
	sampleDigest := project.DigestBytes(sampleData)

	testCases := []struct {
		name         string
		failAttempts int32
		grpcStatus   string
		httpStatus   int
		wantErr      bool
		wantAttempts int32
	}{
		{
			name:         "grpc_14_unavailable_recovers_after_2_failures",
			failAttempts: 2,
			grpcStatus:   "14",
			wantErr:      false,
			wantAttempts: 3,
		},
		{
			name:         "grpc_14_unavailable_exhausts_retries",
			failAttempts: 10,
			grpcStatus:   "14",
			wantErr:      true,
			wantAttempts: 5,
		},
		{
			name:         "grpc_4_deadline_exceeded_recovers",
			failAttempts: 1,
			grpcStatus:   "4",
			wantErr:      false,
			wantAttempts: 2,
		},
		{
			name:         "grpc_8_resource_exhausted_recovers",
			failAttempts: 1,
			grpcStatus:   "8",
			wantErr:      false,
			wantAttempts: 2,
		},
		{
			name:         "http_503_recovers",
			failAttempts: 2,
			httpStatus:   http.StatusServiceUnavailable,
			wantErr:      false,
			wantAttempts: 3,
		},
		{
			name:         "grpc_7_permission_denied_not_retried",
			failAttempts: 5,
			grpcStatus:   "7",
			wantErr:      true,
			wantAttempts: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				n := attempts.Add(1)
				if n <= tc.failAttempts {
					if tc.httpStatus != 0 {
						http.Error(w, "service unavailable", tc.httpStatus)
						return
					}
					w.Header().Set("Content-Type", "application/grpc+proto")
					w.Header().Set("Grpc-Status", tc.grpcStatus)
					w.Header().Set("Grpc-Message", "transient backend error")
					return
				}
				w.Header().Set("Content-Type", "application/grpc+proto")
				w.Header().Set("Grpc-Status", "0")
				var outHdr [5]byte
				_, _ = w.Write(outHdr[:])
			}))
			t.Cleanup(srv.Close)

			client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
				InstanceName:   "projects/test/instances/default",
				BaseURL:        srv.URL,
				ABFSCacheDir:   t.TempDir(),
				HTTPClient:     srv.Client(),
				RetryBaseDelay: time.Millisecond,
				TokenSource:    func(context.Context) (string, error) { return "test-token", nil },
			})
			_, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest})
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected success after transient retry, got: %v", err)
			}
			if got := attempts.Load(); got != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", got, tc.wantAttempts)
			}
		})
	}

	t.Run("context_cancellation_aborts_backoff", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			attempts.Add(1)
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Grpc-Status", "14")
			w.Header().Set("Grpc-Message", "unavailable")
		}))
		t.Cleanup(srv.Close)

		client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
			InstanceName:   "projects/test/instances/default",
			BaseURL:        srv.URL,
			ABFSCacheDir:   t.TempDir(),
			HTTPClient:     srv.Client(),
			RetryBaseDelay: 5 * time.Second,
			TokenSource:    func(context.Context) (string, error) { return "test-token", nil },
		})
		_, err := client.FindMissingBlobs(ctx, []project.RBEDigest{sampleDigest})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
		if attempts.Load() != 1 {
			t.Errorf("expected 1 attempt before cancel during backoff, got %d", attempts.Load())
		}
	})
}
