// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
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

func TestSynthesizeABFSMapKeyAndResultGitBlob(t *testing.T) {
	t.Parallel()

	pkgName := "fuchsia/third_party/clang/linux-amd64"
	instanceID := "git_revision_abc123"

	reqObj1, fromHash1 := project.SynthesizeABFSMapKey(pkgName, instanceID)
	reqObj2, fromHash2 := project.SynthesizeABFSMapKey(pkgName, instanceID)

	if fromHash1 != fromHash2 || string(reqObj1) != string(reqObj2) {
		t.Fatalf("SynthesizeABFSMapKey is not deterministic: %q vs %q", fromHash1, fromHash2)
	}
	if len(fromHash1) != 40 {
		t.Errorf("fromHash length = %d (%q), want 40-char SHA-1 hex", len(fromHash1), fromHash1)
	}

	wantPayload := "cipd-rbe-req:v1:" + pkgName + ":" + instanceID
	wantGitObj := fmt.Sprintf("blob %d\x00%s", len(wantPayload), wantPayload)
	if string(reqObj1) != wantGitObj {
		t.Errorf("reqGitObject = %q, want %q", string(reqObj1), wantGitObj)
	}
	wantSHA1 := sha1.Sum([]byte(wantGitObj))
	if fromHash1 != hex.EncodeToString(wantSHA1[:]) {
		t.Errorf("fromHash = %q, want %q", fromHash1, hex.EncodeToString(wantSHA1[:]))
	}

	// Changing instanceID must produce a distinct SHA-1 key.
	_, otherFromHash := project.SynthesizeABFSMapKey(pkgName, "git_revision_def456")
	if fromHash1 == otherFromHash {
		t.Errorf("expected distinct fromHash when instanceID changes, got %q", fromHash1)
	}

	// Test EncodeRBEResultGitBlob and DecodeRBEResultGitBlob round-trip (with both framed Git blob and raw payload).
	wantTreeDigest := project.RBEDigest{
		Hash:      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		SizeBytes: 24576,
	}
	respGitObj, toHash := project.EncodeRBEResultGitBlob(wantTreeDigest)
	if len(toHash) != 40 {
		t.Errorf("toHash length = %d (%q), want 40-char SHA-1 hex", len(toHash), toHash)
	}
	wantRespPayload := "cipd-rbe-tree:v1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef:24576"
	wantRespGitObj := fmt.Sprintf("blob %d\x00%s", len(wantRespPayload), wantRespPayload)
	if string(respGitObj) != wantRespGitObj {
		t.Errorf("respGitObj = %q, want %q", string(respGitObj), wantRespGitObj)
	}

	decodedFromFramed, err := project.DecodeRBEResultGitBlob(respGitObj)
	if err != nil {
		t.Fatalf("DecodeRBEResultGitBlob(framed) failed: %v", err)
	}
	if decodedFromFramed != wantTreeDigest {
		t.Errorf("decodedFromFramed = %v, want %v", decodedFromFramed, wantTreeDigest)
	}

	decodedFromRaw, err := project.DecodeRBEResultGitBlob([]byte(wantRespPayload))
	if err != nil {
		t.Fatalf("DecodeRBEResultGitBlob(raw) failed: %v", err)
	}
	if decodedFromRaw != wantTreeDigest {
		t.Errorf("decodedFromRaw = %v, want %v", decodedFromRaw, wantTreeDigest)
	}

	if _, err := project.DecodeRBEResultGitBlob([]byte("invalid-payload")); err == nil {
		t.Errorf("expected DecodeRBEResultGitBlob to fail on invalid payload")
	}
}

type mockRBECasfsEnv struct {
	rbeServiceURL string
	abfsCacheDir  string
	client        *project.LiveRBEClient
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
	localMaps := make(map[string][]string)
	casStore := make(map[project.RBEDigest][]byte)

	httpSockPath := filepath.Join(abfsCacheDir, "http.socket")
	httpLn, err := net.Listen("unix", httpSockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpLn.Close() })

	binSockPath := filepath.Join(abfsCacheDir, "socket")
	binLn, err := net.Listen("unix", binSockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binLn.Close() })
	go func() {
		for {
			conn, err := binLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req [21]byte
				if _, err := io.ReadFull(c, req[:]); err != nil {
					return
				}
				_, _ = c.Write([]byte{0})
			}(conn)
		}
	}()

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
	cmMux.HandleFunc("/new-map", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			From string `json:"From"`
			To   string `json:"To"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		localMaps[body.From] = append(localMaps[body.From], body.To)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	cmMux.HandleFunc("/sync/wait", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cmMux.HandleFunc("/map-results", func(w http.ResponseWriter, r *http.Request) {
		var fromHash string
		_ = json.NewDecoder(r.Body).Decode(&fromHash)
		mu.Lock()
		res := localMaps[fromHash]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
	cmMux.HandleFunc("/fetch-map", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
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
			if _, ok := casStore[d]; !ok {
				missing = append(missing, d)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalFindMissingBlobsResponse(missing))
	})
	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) != 1 {
			http.Error(w, "bad grpc frame", http.StatusBadRequest)
			return
		}
		blobs, err := project.UnmarshalBatchUpdateBlobsRequest(frames[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var digests []project.RBEDigest
		mu.Lock()
		for d, data := range blobs {
			casStore[d] = data
			digests = append(digests, d)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalBatchUpdateBlobsResponse(digests))
	})
	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) != 1 {
			http.Error(w, "bad grpc frame", http.StatusBadRequest)
			return
		}
		digests, err := project.UnmarshalBatchReadBlobsRequest(frames[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		found := make(map[project.RBEDigest][]byte)
		mu.Lock()
		for _, d := range digests {
			if data, ok := casStore[d]; ok {
				found[d] = data
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalBatchReadBlobsResponse(found))
	})

	rbeSrv = httptest.NewServer(rbeMux)
	t.Cleanup(rbeSrv.Close)

	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test-rbe/instances/default",
		ServiceAddr:  rbeSrv.URL,
		ABFSCacheDir: abfsCacheDir,
		HTTPClient:   rbeSrv.Client(),
	})

	return &mockRBECasfsEnv{
		rbeServiceURL: rbeSrv.URL,
		abfsCacheDir:  abfsCacheDir,
		client:        client,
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
}

func TestBuildTreeFromInstanceDirAndMaterializeVirtual(t *testing.T) {
	t.Parallel()

	instDir := t.TempDir()
	// Create .cipd metadata directory and .jiri_cache_hash stamp that must be ignored.
	if err := os.MkdirAll(filepath.Join(instDir, ".cipd", "pkgs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, ".cipd", "pkgs", "desc.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, ".jiri_cache_hash"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}

	// Create regular file, executable binary, nested directory, and symlink.
	if err := os.MkdirAll(filepath.Join(instDir, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(instDir, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	binPayload := []byte("#!/bin/sh\necho jq\n")
	libPayload := []byte("libjq-shared-object-payload")
	readmePayload := []byte("jq prebuilt package\n")

	if err := os.WriteFile(filepath.Join(instDir, "bin", "jq-real"), binPayload, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("jq-real", filepath.Join(instDir, "bin", "jq")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "lib", "libjq.so"), libPayload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(instDir, "README.txt"), readmePayload, 0644); err != nil {
		t.Fatal(err)
	}

	tree, blobs, err := project.BuildTreeFromInstanceDir(instDir)
	if err != nil {
		t.Fatalf("BuildTreeFromInstanceDir failed: %v", err)
	}

	// Verify .cipd and .jiri_cache_hash were excluded.
	for _, f := range tree.Root.Files {
		if f.Name == ".jiri_cache_hash" {
			t.Errorf("expected .jiri_cache_hash to be excluded from RBETree")
		}
	}
	for _, d := range tree.Root.Directories {
		if d.Name == ".cipd" {
			t.Errorf("expected .cipd directory to be excluded from RBETree")
		}
	}

	// Materialize virtually into a mock casfs directory and capture xattr calls.
	destDir := t.TempDir()
	var mu sync.Mutex
	recordedXattrs := make(map[string]map[string]string)
	mockSetXattr := func(path, attr string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		rel, err := filepath.Rel(destDir, path)
		if err != nil {
			return err
		}
		if recordedXattrs[rel] == nil {
			recordedXattrs[rel] = make(map[string]string)
		}
		recordedXattrs[rel][attr] = string(data)
		return nil
	}

	if err := project.MaterializeRBETreeVirtual(destDir, tree, mockSetXattr); err != nil {
		t.Fatalf("MaterializeRBETreeVirtual failed: %v", err)
	}

	// Verify regular and executable files are 0-byte placeholders with exact mode and casfs.ari_size xattr.
	wantBinDigest := project.DigestBytes(binPayload)
	wantLibDigest := project.DigestBytes(libPayload)
	wantReadmeDigest := project.DigestBytes(readmePayload)

	if _, ok := blobs[wantBinDigest]; !ok {
		t.Errorf("blobs map missing binary digest %v", wantBinDigest)
	}

	checkVirtualFile := func(relPath string, wantDigest project.RBEDigest, wantExec bool) {
		t.Helper()
		absPath := filepath.Join(destDir, relPath)
		fi, err := os.Lstat(absPath)
		if err != nil {
			t.Fatalf("expected virtual file at %s: %v", relPath, err)
		}
		if fi.Size() != 0 {
			t.Errorf("%s physical size = %d, want 0 before casfs xattr hydration", relPath, fi.Size())
		}
		gotExec := fi.Mode()&0111 != 0
		if gotExec != wantExec {
			t.Errorf("%s executable = %v (mode %o), want %v", relPath, gotExec, fi.Mode(), wantExec)
		}
		wantARI := fmt.Sprintf("rbe:%s:%d:%d", wantDigest.Hash, wantDigest.SizeBytes, wantDigest.SizeBytes)
		gotARI := recordedXattrs[relPath][project.CasfsARISizeXattr]
		if gotARI != wantARI {
			t.Errorf("%s xattr[%q] = %q, want %q", relPath, project.CasfsARISizeXattr, gotARI, wantARI)
		}
	}

	checkVirtualFile(filepath.Join("bin", "jq-real"), wantBinDigest, true)
	checkVirtualFile(filepath.Join("lib", "libjq.so"), wantLibDigest, false)
	checkVirtualFile("README.txt", wantReadmeDigest, false)

	// Verify symlink was created properly.
	symTarget, err := os.Readlink(filepath.Join(destDir, "bin", "jq"))
	if err != nil {
		t.Fatalf("expected symlink at bin/jq: %v", err)
	}
	if symTarget != "jq-real" {
		t.Errorf("symlink target = %q, want %q", symTarget, "jq-real")
	}
}

func TestEnsureDestinationViaRBE_HybridABFSMapsAndTTLRefresh(t *testing.T) {
	t.Parallel()

	mockEnv := startMockRBECasfsEnv(t)
	rbeClient := mockEnv.client

	instHost := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/rust/host/linux-amd64",
		Version:    "git_revision:rust1",
		InstanceID: "iid-rust-host-00000000000000000000000001",
	}
	instTarget := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/rust/target/fuchsia",
		Version:    "git_revision:rust1",
		InstanceID: "iid-rust-target-000000000000000000000002",
	}
	dest := project.WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", "third_party", "rust", "linux-x64"),
		Instances: []project.PackageCacheInstance{instHost, instTarget},
	}

	// --- Workspace 1 (First caller after a CIPD roll: Cache Miss -> Write-Back to RBE CAS + abfs-maps) ---
	ctx1 := xtest.NewContext(t)
	checkout1 := jiri.CheckoutFromContext(ctx1)

	rustcBytes := []byte("ELF-rustc-binary-payload")
	hostStdBytes := []byte("libstd-host.rlib")
	fuchsiaStdBytes := []byte("libstd-fuchsia-sysroot.rlib")

	fetchFixture := func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		switch inst.InstanceID {
		case instHost.InstanceID:
			if err := os.MkdirAll(filepath.Join(destDir, "bin"), 0755); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(destDir, "lib", "rustlib", "x86_64-unknown-linux-gnu"), 0755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(destDir, "bin", "rustc"), rustcBytes, 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "lib", "rustlib", "x86_64-unknown-linux-gnu", "libstd.rlib"), hostStdBytes, 0644)
		case instTarget.InstanceID:
			if err := os.MkdirAll(filepath.Join(destDir, "lib", "rustlib", "x86_64-unknown-fuchsia"), 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "lib", "rustlib", "x86_64-unknown-fuchsia", "libstd.rlib"), fuchsiaStdBytes, 0644)
		default:
			return fmt.Errorf("unexpected instance %+v", inst)
		}
	}

	xattrs1 := make(map[string]string)
	recordXattr1 := func(path, attr string, data []byte) error {
		rel, err := filepath.Rel(checkout1.Root, path)
		if err != nil {
			return err
		}
		xattrs1[rel+"#"+attr] = string(data)
		return nil
	}

	ttlWindow := 7 * 24 * time.Hour
	hits1, misses1, err := project.EnsureDestinationViaRBE(ctx1, checkout1.Root, dest, rbeClient, fetchFixture, recordXattr1, 5, ttlWindow)
	if err != nil {
		t.Fatalf("Workspace 1 EnsureDestinationViaRBE failed: %v", err)
	}
	if hits1 != 0 || misses1 != 2 {
		t.Errorf("Workspace 1 (cold RBE) hits=%d misses=%d, want hits=0 misses=2", hits1, misses1)
	}
	if _, err := os.Stat(checkout1.PackageCacheDir()); !os.IsNotExist(err) {
		t.Errorf("expected Workspace 1 .jiri_root/packages to never be created by EnsureDestinationViaRBE, got err=%v", err)
	}

	// Verify Option 1 abfs-maps pointer objects (fromHash -> toHash Git blobs) were written!
	_, fromHashHost := project.SynthesizeABFSMapKey(instHost.Name, instHost.InstanceID)
	toHashesHost, err := rbeClient.MapResults(ctx1, fromHashHost)
	if err != nil || len(toHashesHost) != 1 {
		t.Fatalf("expected 1 abfs-maps result for %s (%s), got %v (err=%v)", instHost.Name, fromHashHost, toHashesHost, err)
	}
	toGitObj, foundObj, err := rbeClient.GetGitObject(ctx1, toHashesHost[0])
	if err != nil || !foundObj {
		t.Fatalf("expected target Git blob %s in abfs-maps store (found=%v, err=%v)", toHashesHost[0], foundObj, err)
	}
	hostTreeDigest, err := project.DecodeRBEResultGitBlob(toGitObj)
	if err != nil || hostTreeDigest.Hash == "" {
		t.Fatalf("DecodeRBEResultGitBlob failed: digest=%v, err=%v", hostTreeDigest, err)
	}

	// Sub-case 1 (Fresh Stamp < 7 days): Re-running on Workspace 1 short-circuits immediately with (0, 0).
	hits1Repeat, misses1Repeat, err := project.EnsureDestinationViaRBE(ctx1, checkout1.Root, dest, rbeClient, fetchFixture, recordXattr1, 5, ttlWindow)
	if err != nil {
		t.Fatalf("Workspace 1 repeat EnsureDestinationViaRBE failed: %v", err)
	}
	if hits1Repeat != 0 || misses1Repeat != 0 {
		t.Errorf("Workspace 1 repeat hits=%d misses=%d, want hits=0 misses=0 (fresh stamp short-circuit)", hits1Repeat, misses1Repeat)
	}

	// --- Workspace 2 (Second caller: abfs-maps + RBE CAS Hit without invoking InstanceFetcher!) ---
	ctx2 := xtest.NewContext(t)
	checkout2 := jiri.CheckoutFromContext(ctx2)

	failFetcher := func(_ context.Context, inst project.PackageCacheInstance, _ string, _ uint) error {
		return fmt.Errorf("InstanceFetcher should not be called on warm RBE hit for %s", inst.Name)
	}

	xattrs2 := make(map[string]string)
	recordXattr2 := func(path, attr string, data []byte) error {
		rel, err := filepath.Rel(checkout2.Root, path)
		if err != nil {
			return err
		}
		xattrs2[rel+"#"+attr] = string(data)
		return nil
	}

	hits2, misses2, err := project.EnsureDestinationViaRBE(ctx2, checkout2.Root, dest, rbeClient, failFetcher, recordXattr2, 5, ttlWindow)
	if err != nil {
		t.Fatalf("Workspace 2 EnsureDestinationViaRBE (warm RBE) failed: %v", err)
	}
	if hits2 != 2 || misses2 != 0 {
		t.Errorf("Workspace 2 (warm RBE) hits=%d misses=%d, want hits=2 misses=0", hits2, misses2)
	}
	if _, err := os.Stat(checkout2.PackageCacheDir()); !os.IsNotExist(err) {
		t.Errorf("expected Workspace 2 .jiri_root/packages to never be created, got err=%v", err)
	}
	if diff := cmp.Diff(xattrs1, xattrs2); diff != "" {
		t.Errorf("Workspace 2 virtualized xattrs differed from Workspace 1 (-want +got):\n%s", diff)
	}

	// Sub-case 2 (Stale Stamp > 7 days, Blobs Still Alive in RBE CAS):
	// Age Workspace 2's .jiri_cache_hash stamp to 8 days ago. EnsureDestinationViaRBE must verify blobs via
	// FindMissingBlobs and touch the stamp's mtime to now WITHOUT invoking failFetcher!
	stamp2 := dest.Stamp(checkout2.Root)
	eightDaysAgo := time.Now().Add(-8 * 24 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(stamp2.Path(), eightDaysAgo, eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	if !stamp2.NeedsTTLRefresh(ttlWindow, time.Now()) {
		t.Fatal("expected 8-day-old stamp to need TTL refresh under 7-day window")
	}

	beforeRefreshCalls := rbeClient.FindMissingCalls()
	hits2Refresh, misses2Refresh, err := project.EnsureDestinationViaRBE(ctx2, checkout2.Root, dest, rbeClient, failFetcher, recordXattr2, 5, ttlWindow)
	if err != nil {
		t.Fatalf("Workspace 2 TTL refresh with live RBE blobs failed: %v", err)
	}
	if hits2Refresh != 2 || misses2Refresh != 0 {
		t.Errorf("Workspace 2 TTL refresh hits=%d misses=%d, want hits=2 misses=0", hits2Refresh, misses2Refresh)
	}
	if rbeClient.FindMissingCalls() <= beforeRefreshCalls {
		t.Errorf("expected FindMissingBlobs to be called during stale stamp TTL refresh")
	}
	if stamp2.NeedsTTLRefresh(ttlWindow, time.Now()) {
		t.Errorf("expected stamp mtime to be refreshed after successful TTL refresh")
	}

	// Sub-case 3 (Stale Stamp > 7 days AND a File Blob Expired from RBE CAS):
	// Age Workspace 1's stamp to 8 days ago and evict rustcBytes from RBE CAS while leaving abfs-maps intact.
	stamp1 := dest.Stamp(checkout1.Root)
	if err := os.Chtimes(stamp1.Path(), eightDaysAgo, eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	rustcDigest := project.DigestBytes(rustcBytes)
	mockEnv.evictBlob(rustcDigest)

	hitsEvict, missesEvict, err := project.EnsureDestinationViaRBE(ctx1, checkout1.Root, dest, rbeClient, fetchFixture, recordXattr1, 5, ttlWindow)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE after partial blob eviction during TTL refresh failed: %v", err)
	}
	if hitsEvict != 1 || missesEvict != 1 {
		t.Errorf("after partial eviction: hits=%d misses=%d, want hits=1 (instTarget) misses=1 (instHost)", hitsEvict, missesEvict)
	}
	if stamp1.NeedsTTLRefresh(ttlWindow, time.Now()) {
		t.Errorf("expected Workspace 1 stamp mtime to be refreshed after eviction recovery")
	}
	// Verify rustcDigest was re-uploaded to RBE CAS during eviction recovery.
	missingAfterRecovery, err := rbeClient.FindMissingBlobs(ctx1, []project.RBEDigest{rustcDigest})
	if err != nil || len(missingAfterRecovery) != 0 {
		t.Errorf("expected evicted blob %s to be restored in RBE CAS, missing=%v (err=%v)", rustcDigest, missingAfterRecovery, err)
	}
}

func TestLiveRBEClient_ABFSMapsViaCacheman(t *testing.T) {
	t.Parallel()

	// Use a short directory path under /tmp for Unix domain sockets (108-char sun_path limit).
	abfsCacheDir, err := os.MkdirTemp("", "jiri-cm-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abfsCacheDir) })

	var mu sync.Mutex
	notifiedBlobs := make(map[string]bool)
	notifiedCh := make(chan string, 10)
	localMaps := make(map[string][]string)
	remoteMaps := make(map[string][]string)
	remoteBlobs := make(map[string][]byte)
	syncWaitCalls := 0

	// 1. Start mock binary UDS server at <abfsCacheDir>/socket.
	binSockPath := filepath.Join(abfsCacheDir, "socket")
	binLn, err := net.Listen("unix", binSockPath)
	if err != nil {
		t.Fatalf("failed to listen on binary socket %s: %v", binSockPath, err)
	}
	t.Cleanup(func() { _ = binLn.Close() })

	go func() {
		for {
			conn, err := binLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var op [1]byte
				if _, err := io.ReadFull(c, op[:]); err != nil {
					return
				}
				switch op[0] {
				case 0x07: // NewBlobType (20-byte SHA-1)
					var rawHash [20]byte
					if _, err := io.ReadFull(c, rawHash[:]); err != nil {
						return
					}
					sha1Hex := hex.EncodeToString(rawHash[:])
					mu.Lock()
					notifiedBlobs[sha1Hex] = true
					mu.Unlock()
					notifiedCh <- sha1Hex
				case 0x01: // FetchBlobType (4-byte RequestID + 20-byte SHA-1)
					var reqBuf [24]byte
					if _, err := io.ReadFull(c, reqBuf[:]); err != nil {
						return
					}
					reqID := binary.LittleEndian.Uint32(reqBuf[:4])
					sha1Hex := hex.EncodeToString(reqBuf[4:24])
					mu.Lock()
					payload, ok := remoteBlobs[sha1Hex]
					mu.Unlock()

					var resp [6]byte
					resp[0] = 0x02 // FetchBlobResponseType
					binary.LittleEndian.PutUint32(resp[1:5], reqID)
					if ok {
						blobPath := filepath.Join(abfsCacheDir, "blobs", sha1Hex[:3], sha1Hex[3:])
						_ = os.MkdirAll(filepath.Dir(blobPath), 0755)
						_ = os.WriteFile(blobPath, payload, 0644)
						resp[5] = 0x01 // ResultSuccess
					} else {
						resp[5] = 0x02 // ResultNotFound
					}
					_, _ = c.Write(resp[:])
				}
			}(conn)
		}
	}()

	// 2. Start mock HTTP UDS server at <abfsCacheDir>/http.socket.
	httpSockPath := filepath.Join(abfsCacheDir, "http.socket")
	httpLn, err := net.Listen("unix", httpSockPath)
	if err != nil {
		t.Fatalf("failed to listen on http.socket %s: %v", httpSockPath, err)
	}
	t.Cleanup(func() { _ = httpLn.Close() })

	mux := http.NewServeMux()
	mux.HandleFunc("/new-map", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			From      string `json:"From"`
			To        string `json:"To"`
			LocalOnly bool   `json:"LocalOnly"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		localMaps[body.From] = append(localMaps[body.From], body.To)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/sync/wait", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		syncWaitCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/map-results", func(w http.ResponseWriter, r *http.Request) {
		var fromHash string
		if err := json.NewDecoder(r.Body).Decode(&fromHash); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		res := localMaps[fromHash]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
	mux.HandleFunc("/fetch-map", func(w http.ResponseWriter, r *http.Request) {
		var fromHash string
		if err := json.NewDecoder(r.Body).Decode(&fromHash); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		rem, ok := remoteMaps[fromHash]
		if ok {
			localMaps[fromHash] = append([]string(nil), rem...)
		}
		mu.Unlock()
		if !ok {
			http.Error(w, "map not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(httpLn) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		ABFSCacheDir: abfsCacheDir,
		TokenSource:  func(context.Context) (string, error) { return "test-token", nil },
	})

	ctx := context.Background()
	pkgName := "fuchsia/third_party/jq/linux-amd64"
	instID := "git_revision_jq_123"
	wantTreeDigest := project.RBEDigest{
		Hash:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SizeBytes: 1024,
	}

	// Test write path: RecordTreeDigestViaABFSMaps writes raw payload to blobs/, notifies binary socket,
	// posts /new-map, and waits for /sync/wait.
	if err := project.RecordTreeDigestViaABFSMaps(ctx, client, pkgName, instID, wantTreeDigest); err != nil {
		t.Fatalf("RecordTreeDigestViaABFSMaps failed: %v", err)
	}

	_, fromHash := project.SynthesizeABFSMapKey(pkgName, instID)
	_, toHash := project.EncodeRBEResultGitBlob(wantTreeDigest)
	for range 2 {
		<-notifiedCh
	}

	mu.Lock()
	if !notifiedBlobs[fromHash] || !notifiedBlobs[toHash] {
		t.Errorf("expected binary socket NewBlobType notification for both %s and %s, got %v", fromHash, toHash, notifiedBlobs)
	}
	if syncWaitCalls == 0 {
		t.Errorf("expected /sync/wait to be called after /new-map")
	}
	mu.Unlock()

	// Verify local read hit.
	gotDigest, found, err := project.ResolveTreeDigestViaABFSMaps(ctx, client, pkgName, instID)
	if err != nil || !found {
		t.Fatalf("ResolveTreeDigestViaABFSMaps (local hit) failed: found=%v, err=%v", found, err)
	}
	if gotDigest != wantTreeDigest {
		t.Errorf("gotDigest = %v, want %v", gotDigest, wantTreeDigest)
	}

	// Test cold remote fetch path: seed remoteMaps and remoteBlobs for a second package that is NOT on local disk.
	pkgName2 := "fuchsia/third_party/clang/linux-amd64"
	instID2 := "git_revision_clang_456"
	wantTreeDigest2 := project.RBEDigest{
		Hash:      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		SizeBytes: 8192,
	}
	_, fromHash2 := project.SynthesizeABFSMapKey(pkgName2, instID2)
	respGitObj2, toHash2 := project.EncodeRBEResultGitBlob(wantTreeDigest2)
	_, rawPayload2, _ := bytes.Cut(respGitObj2, []byte{0})

	mu.Lock()
	remoteMaps[fromHash2] = []string{toHash2}
	remoteBlobs[toHash2] = rawPayload2
	mu.Unlock()

	gotDigest2, found2, err := project.ResolveTreeDigestViaABFSMaps(ctx, client, pkgName2, instID2)
	if err != nil || !found2 {
		t.Fatalf("ResolveTreeDigestViaABFSMaps (remote fetch via /fetch-map + binary FetchBlobType) failed: found=%v, err=%v", found2, err)
	}
	if gotDigest2 != wantTreeDigest2 {
		t.Errorf("gotDigest2 = %v, want %v", gotDigest2, wantTreeDigest2)
	}
}

func TestLiveRBEClient_REAPICASAndByteStream(t *testing.T) {
	t.Parallel()

	abfsCacheDir, err := os.MkdirTemp("", "jiri-cm-rbe-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abfsCacheDir) })

	// Set up minimal cacheman HTTP socket for abfs-maps in the same test.
	var mu sync.Mutex
	localMaps := make(map[string][]string)
	casStore := make(map[project.RBEDigest][]byte)
	bytestreamWriteCalls := 0
	bytestreamReadCalls := 0

	httpSockPath := filepath.Join(abfsCacheDir, "http.socket")
	httpLn, err := net.Listen("unix", httpSockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpLn.Close() })

	binSockPath := filepath.Join(abfsCacheDir, "socket")
	binLn, err := net.Listen("unix", binSockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binLn.Close() })
	go func() {
		for {
			conn, err := binLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req [21]byte
				if _, err := io.ReadFull(c, req[:]); err != nil {
					return
				}
				_, _ = c.Write([]byte{0})
			}(conn)
		}
	}()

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
	cmMux.HandleFunc("/new-map", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			From string `json:"From"`
			To   string `json:"To"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		localMaps[body.From] = append(localMaps[body.From], body.To)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	cmMux.HandleFunc("/sync/wait", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cmMux.HandleFunc("/map-results", func(w http.ResponseWriter, r *http.Request) {
		var fromHash string
		_ = json.NewDecoder(r.Body).Decode(&fromHash)
		mu.Lock()
		res := localMaps[fromHash]
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(res)
	})
	cmMux.HandleFunc("/fetch-map", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	cmSrv := &http.Server{Handler: cmMux}
	go func() { _ = cmSrv.Serve(httpLn) }()
	t.Cleanup(func() { _ = cmSrv.Close() })

	// Helper to read gRPC frames from request body.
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

	// Start mock RBE gRPC server.
	rbeMux := http.NewServeMux()
	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs", func(w http.ResponseWriter, r *http.Request) {
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer mock-oauth-token" {
			http.Error(w, "unauthorized: "+gotAuth, http.StatusUnauthorized)
			return
		}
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
			if _, ok := casStore[d]; !ok {
				missing = append(missing, d)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalFindMissingBlobsResponse(missing))
	})

	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) != 1 {
			http.Error(w, "bad grpc frame", http.StatusBadRequest)
			return
		}
		blobs, err := project.UnmarshalBatchUpdateBlobsRequest(frames[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var digests []project.RBEDigest
		mu.Lock()
		for d, data := range blobs {
			casStore[d] = data
			digests = append(digests, d)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalBatchUpdateBlobsResponse(digests))
	})

	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) != 1 {
			http.Error(w, "bad grpc frame", http.StatusBadRequest)
			return
		}
		digests, err := project.UnmarshalBatchReadBlobsRequest(frames[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		found := make(map[project.RBEDigest][]byte)
		mu.Lock()
		for _, d := range digests {
			if data, ok := casStore[d]; ok {
				found[d] = data
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalBatchReadBlobsResponse(found))
	})

	rbeMux.HandleFunc("/google.bytestream.ByteStream/Write", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) == 0 {
			http.Error(w, "bad bytestream write", http.StatusBadRequest)
			return
		}
		var buf bytes.Buffer
		var resName string
		for _, f := range frames {
			rn, chunk, _, err := project.UnmarshalByteStreamWriteRequest(f)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if rn != "" {
				resName = rn
			}
			buf.Write(chunk)
		}
		if !strings.Contains(resName, "/uploads/") {
			http.Error(w, "invalid upload resource_name: "+resName, http.StatusBadRequest)
			return
		}
		data := buf.Bytes()
		d := project.DigestBytes(data)
		mu.Lock()
		bytestreamWriteCalls++
		casStore[d] = data
		mu.Unlock()
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		writeGRPCFrame(w, project.MarshalByteStreamWriteResponse(int64(len(data))))
	})

	rbeMux.HandleFunc("/google.bytestream.ByteStream/Read", func(w http.ResponseWriter, r *http.Request) {
		frames, err := readGRPCFrames(r.Body)
		if err != nil || len(frames) != 1 {
			http.Error(w, "bad bytestream read", http.StatusBadRequest)
			return
		}
		resName, err := project.UnmarshalByteStreamReadRequest(frames[0])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var targetDigest project.RBEDigest
		var data []byte
		mu.Lock()
		bytestreamReadCalls++
		for d, b := range casStore {
			if strings.HasSuffix(resName, fmt.Sprintf("/blobs/%s/%d", d.Hash, d.SizeBytes)) {
				targetDigest = d
				data = b
				break
			}
		}
		mu.Unlock()
		if targetDigest.Hash == "" {
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Grpc-Status", "5")
			return
		}
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		// Stream back in 2 chunks to verify multi-frame ByteStream.Read reassembly!
		mid := len(data) / 2
		writeGRPCFrame(w, project.MarshalByteStreamReadResponse(data[:mid]))
		writeGRPCFrame(w, project.MarshalByteStreamReadResponse(data[mid:]))
	})

	rbeSrv = httptest.NewServer(rbeMux)
	t.Cleanup(rbeSrv.Close)

	liveClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/example-rbe/instances/default",
		BaseURL:      rbeSrv.URL,
		ABFSCacheDir: abfsCacheDir,
		HTTPClient:   rbeSrv.Client(),
		TokenSource:  func(context.Context) (string, error) { return "mock-oauth-token", nil },
	})

	// Test small file (< 2 MB) + large file (> 2 MB, triggers ByteStream.Write & ByteStream.Read) end-to-end!
	smallPayload := []byte("#!/bin/sh\necho small-tool\n")
	largePayload := bytes.Repeat([]byte("LARGE-ELF-SECTION-"), 150000) // ~2.7 MB (> 2 MB threshold)

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/clang/linux-amd64",
		Version:    "git_revision:clang1",
		InstanceID: "iid-clang-live-000000000000000000000001",
	}
	dest := project.WorkspaceDestination{
		RelPath:   filepath.Join("prebuilt", "third_party", "clang", "linux-x64"),
		Instances: []project.PackageCacheInstance{inst},
	}

	// Workspace 1: cold cache -> uploads smallPayload via BatchUpdateBlobs and largePayload via ByteStream.Write!
	ctx1 := xtest.NewContext(t)
	checkout1 := jiri.CheckoutFromContext(ctx1)
	fetchClang := func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		if err := os.MkdirAll(filepath.Join(destDir, "bin"), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(destDir, "bin", "clang-wrap"), smallPayload, 0755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(destDir, "bin", "clang-real"), largePayload, 0755)
	}

	hits1, misses1, err := project.EnsureDestinationViaRBE(ctx1, checkout1.Root, dest, liveClient, fetchClang, nil, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("Workspace 1 EnsureDestinationViaRBE with LiveRBEClient failed: %v", err)
	}
	if hits1 != 0 || misses1 != 1 {
		t.Errorf("Workspace 1 hits=%d misses=%d, want hits=0 misses=1", hits1, misses1)
	}
	mu.Lock()
	if bytestreamWriteCalls != 1 {
		t.Errorf("bytestreamWriteCalls = %d, want 1 (for >2MB blob)", bytestreamWriteCalls)
	}
	mu.Unlock()

	// Workspace 2: warm RBE hit -> materializes virtual casfs placeholders without invoking InstanceFetcher!
	ctx2 := xtest.NewContext(t)
	checkout2 := jiri.CheckoutFromContext(ctx2)

	hits2, misses2, err := project.EnsureDestinationViaRBE(ctx2, checkout2.Root, dest, liveClient, func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
		return fmt.Errorf("InstanceFetcher should not be called on warm hit")
	}, nil, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("Workspace 2 EnsureDestinationViaRBE with LiveRBEClient failed: %v", err)
	}
	if hits2 != 1 || misses2 != 0 {
		t.Errorf("Workspace 2 hits=%d misses=%d, want hits=1 misses=0", hits2, misses2)
	}

	// Verify BatchReadBlobs (for <2MB) and ByteStream.Read (for >2MB) round-trip against LiveRBEClient.
	smallDigest := project.DigestBytes(smallPayload)
	largeDigest := project.DigestBytes(largePayload)
	readBlobs, err := liveClient.BatchReadBlobs(ctx2, []project.RBEDigest{smallDigest, largeDigest})
	if err != nil {
		t.Fatalf("liveClient.BatchReadBlobs failed: %v", err)
	}
	mu.Lock()
	if bytestreamReadCalls != 1 {
		t.Errorf("bytestreamReadCalls = %d, want 1 (for >2MB blob)", bytestreamReadCalls)
	}
	mu.Unlock()
	if !bytes.Equal(readBlobs[smallDigest], smallPayload) {
		t.Errorf("BatchReadBlobs smallPayload mismatch (len=%d)", len(readBlobs[smallDigest]))
	}
	if !bytes.Equal(readBlobs[largeDigest], largePayload) {
		t.Errorf("BatchReadBlobs largePayload mismatch (len=%d, want %d)", len(readBlobs[largeDigest]), len(largePayload))
	}
}

func TestNewRBEClientForCheckout_RequiresConfiguration(t *testing.T) {
	t.Parallel()

	if _, err := project.NewRBEClientForCheckout(nil); err == nil {
		t.Fatal("expected error when checkout is nil")
	}
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{}); err == nil {
		t.Fatal("expected error when RBE instance, service, and ABFS cache dir are not configured")
	}
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{
		RBEInstance: "projects/p/instances/default",
		RBEService:  "rbe.example.com:443",
	}); err == nil {
		t.Fatal("expected error when abfsCacheDir is missing")
	}
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{
		RBEInstance:  "projects/p/instances/default",
		ABFSCacheDir: "/tmp/abfs",
	}); err == nil {
		t.Fatal("expected error when rbeService is missing")
	}
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{
		RBEService:   "rbe.example.com:443",
		ABFSCacheDir: "/tmp/abfs",
	}); err == nil {
		t.Fatal("expected error when rbeInstance is missing")
	}

	client, err := project.NewRBEClientForCheckout(&jiri.Checkout{
		RBEInstance:  "projects/p/instances/default",
		RBEService:   "rbe.example.com:443",
		ABFSCacheDir: "/tmp/abfs",
	})
	if err != nil || client == nil {
		t.Fatalf("expected valid LiveRBEClient when all settings are provided, got err=%v", err)
	}
}

func TestEnsureDestinationViaRBE_ColdMissSeedsLocalARICache(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	abfsCacheDir := mockEnv.abfsCacheDir
	checkout.ABFSCacheDir = abfsCacheDir

	rbeClient := mockEnv.client
	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/jq/linux-amd64",
		InstanceID: "git_revision_jq_seed_test",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/jq/linux-x64",
		Instances: []project.PackageCacheInstance{inst},
	}

	jqBytes := []byte("#!/bin/sh\necho jq-seeded-in-aris\n")
	jqDigest := project.DigestBytes(jqBytes)

	var unpackedDirSeen string
	fetchFn := func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		unpackedDirSeen = destDir
		binDir := filepath.Join(destDir, "bin")
		if err := os.MkdirAll(binDir, 0755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(binDir, "jq"), jqBytes, 0755)
	}

	hits, misses, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, rbeClient, fetchFn, nil, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}
	if hits != 0 || misses != 1 {
		t.Fatalf("got hits=%d misses=%d, want hits=0 misses=1", hits, misses)
	}

	// Verify the temporary unpack directory was created under <abfsCacheDir>/tmp and cleaned up.
	if !strings.HasPrefix(unpackedDirSeen, filepath.Join(abfsCacheDir, "tmp")) {
		t.Errorf("unpackedDirSeen = %q, want prefix %q (same filesystem as aris/)", unpackedDirSeen, filepath.Join(abfsCacheDir, "tmp"))
	}
	if _, err := os.Stat(unpackedDirSeen); !os.IsNotExist(err) {
		t.Errorf("expected temporary unpack dir %q to be removed, got err=%v", unpackedDirSeen, err)
	}

	// Verify the unpacked file was moved into <abfsCacheDir>/aris/<sha1[:3]>/<sha1[3:]>
	// so casfs can open it directly without downloading it a second time from RBE CAS.
	wantARIPath := project.ABFSARICachePath(abfsCacheDir, jqDigest)
	gotBytes, err := os.ReadFile(wantARIPath)
	if err != nil {
		t.Fatalf("expected seeded ARI file at %s, got err: %v", wantARIPath, err)
	}
	if !bytes.Equal(gotBytes, jqBytes) {
		t.Errorf("seeded ARI file content = %q, want %q", gotBytes, jqBytes)
	}
}

func TestEnsureDestinationViaRBE_MultipleMapResultsSkipsInvalidCandidate(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	rbeClient := mockEnv.client

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/jq/linux-amd64",
		InstanceID: "tN0CPJbV2YwiOaYednM1g02wDkO-rJAKRCuRfwg6UKkC",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/jq/linux-x64",
		Instances: []project.PackageCacheInstance{inst},
	}

	// 1. Seed a valid JSON RBETree and its file blob in RBE CAS and abfs-maps.
	jqBytes := []byte("#!/bin/sh\necho jq-valid-json\n")
	jqDigest := project.DigestBytes(jqBytes)
	validTree := &project.RBETree{
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{
				{
					Name: "bin",
					Files: []project.RBEFileNode{
						{Name: "jq", Digest: jqDigest, IsExecutable: true},
					},
				},
			},
		},
	}
	validTreeBytes := validTree.MarshalJSONBytes()
	validTreeDigest := project.DigestBytes(validTreeBytes)
	if err := rbeClient.BatchUpdateBlobs(ctx, map[project.RBEDigest][]byte{
		jqDigest:        jqBytes,
		validTreeDigest: validTreeBytes,
	}); err != nil {
		t.Fatal(err)
	}
	if err := project.RecordTreeDigestViaABFSMaps(ctx, rbeClient, inst.Name, inst.InstanceID, validTreeDigest); err != nil {
		t.Fatal(err)
	}

	// 2. Also register a second mapping whose target blob is non-JSON (simulating an older
	// protobuf RBETree entry that sorts after the valid JSON entry in cacheman's /map-results).
	legacyProtoBytes := []byte{0x0a, 0x10, 0x91, 0x92, 0x93}
	legacyDigest := project.DigestBytes(legacyProtoBytes)
	if err := rbeClient.BatchUpdateBlobs(ctx, map[project.RBEDigest][]byte{
		legacyDigest: legacyProtoBytes,
	}); err != nil {
		t.Fatal(err)
	}
	if err := project.RecordTreeDigestViaABFSMaps(ctx, rbeClient, inst.Name, inst.InstanceID, legacyDigest); err != nil {
		t.Fatal(err)
	}

	// 3. EnsureDestinationViaRBE must skip the unparseable legacy candidate and succeed as a warm RBE hit
	// without invoking the CIPD fallback fetcher.
	cipdCalled := false
	failFetcher := func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
		cipdCalled = true
		return fmt.Errorf("unexpected CIPD fallback when a valid JSON RBETree candidate exists in abfs-maps")
	}
	hits, misses, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, rbeClient, failFetcher, nil, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}
	if cipdCalled || hits != 1 || misses != 0 {
		t.Fatalf("got cipdCalled=%v hits=%d misses=%d, want cipdCalled=false hits=1 misses=0", cipdCalled, hits, misses)
	}
}

func TestEnsureDestinationViaRBE_EmptyFileSeedsARICache(t *testing.T) {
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

	fetchFn := func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		pkgDir := filepath.Join(destDir, "lib", "pkg")
		if err := os.MkdirAll(pkgDir, 0755); err != nil {
			return err
		}
		// 0-byte __init__.py file!
		return os.WriteFile(filepath.Join(pkgDir, "__init__.py"), nil, 0644)
	}

	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, fetchFn, nil, 5, 7*24*time.Hour); err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}

	// casfs's cas_blob_load opens <abfsCacheDir>/aris/<sha1[:3]>/<sha1[3:]> unconditionally for every cas_type_ari file,
	// including 0-byte files (e3b0c442...). Verify the 0-byte ARI file exists in aris/!
	emptyARIPath := project.ABFSARICachePath(mockEnv.abfsCacheDir, project.EmptyDirectoryDigest)
	fi, err := os.Stat(emptyARIPath)
	if err != nil {
		t.Fatalf("expected 0-byte ARI backing file at %s so casfs open() does not fail with ENOENT, got err: %v", emptyARIPath, err)
	}
	if fi.Size() != 0 {
		t.Errorf("0-byte ARI backing file size = %d, want 0", fi.Size())
	}
}

func TestEnsureDestinationViaRBE_ConcurrentCallersDoNotClobberEachOther(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir

	inst := project.PackageCacheInstance{
		Name:       "fuchsia/third_party/ninja/linux-amd64",
		InstanceID: "git_revision_ninja_concurrent",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/ninja/linux-x64",
		Instances: []project.PackageCacheInstance{inst},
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
			_, _, errs[idx] = project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, fetchFn, nil, 5, 7*24*time.Hour)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Errorf("concurrent EnsureDestinationViaRBE invoked fetchInstance %d times, want 1 (serialized by destination lock)", got)
	}
	if _, err := os.Stat(checkout.PackageCacheDir()); !os.IsNotExist(err) {
		t.Errorf("expected .jiri_root/packages not to be created by destination locking, got err=%v", err)
	}
}

func TestBatchUpdateBlobs_DetectsTruncatedResponse(t *testing.T) {
	t.Parallel()

	// Verify VerifyBatchUpdateBlobsResponse rejects a response that omits expected blob acknowledgements.
	blobData := []byte("blob-payload")
	blobDigest := project.DigestBytes(blobData)

	rbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		// Write an empty BatchUpdateBlobsResponse (0 responses for 1 uploaded blob).
		var hdr [5]byte
		_, _ = w.Write(hdr[:])
	}))
	t.Cleanup(rbeSrv.Close)

	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test-rbe/instances/default",
		BaseURL:      rbeSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   rbeSrv.Client(),
	})

	err := client.BatchUpdateBlobs(context.Background(), map[project.RBEDigest][]byte{
		blobDigest: blobData,
	})
	if err == nil {
		t.Fatalf("expected BatchUpdateBlobs to fail when server returns empty BatchUpdateBlobsResponse for 1 uploaded blob")
	}
}

func TestBuildTreeAndFilePathsFromInstanceDir_AndNonCasfsRejection(t *testing.T) {
	instDir := t.TempDir()
	binDir := filepath.Join(instDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\necho stream-digest\n")
	binPath := filepath.Join(binDir, "tool")
	if err := os.WriteFile(binPath, payload, 0755); err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(instDir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0644); err != nil {
		t.Fatal(err)
	}

	gotFileDigest, err := project.DigestFile(binPath)
	if err != nil {
		t.Fatalf("DigestFile failed: %v", err)
	}
	if want := project.DigestBytes(payload); gotFileDigest != want {
		t.Errorf("DigestFile = %v, want %v", gotFileDigest, want)
	}

	tree, filePaths, err := project.BuildTreeAndFilePathsFromInstanceDir(instDir)
	if err != nil {
		t.Fatalf("BuildTreeAndFilePathsFromInstanceDir failed: %v", err)
	}
	if filePaths[gotFileDigest] != binPath {
		t.Errorf("filePaths[%v] = %q, want %q", gotFileDigest, filePaths[gotFileDigest], binPath)
	}
	if filePaths[project.EmptyDirectoryDigest] != emptyPath {
		t.Errorf("filePaths[EmptyDirectoryDigest] = %q, want %q", filePaths[project.EmptyDirectoryDigest], emptyPath)
	}

	// Verify that when the non-casfs xattr fallback is disabled (production behavior),
	// MaterializeRBETreeVirtual fails with an error on a standard non-casfs directory
	// instead of silently writing user.casfs.ari_size and leaving 0-byte files.
	restore := project.SetAllowNonCasfsXattrFallbackForTest(false)
	defer restore()

	nonCasfsDest := t.TempDir()
	if err := project.MaterializeRBETreeVirtual(nonCasfsDest, tree, nil); err == nil {
		t.Fatalf("expected MaterializeRBETreeVirtual to fail on non-casfs filesystem when fallback is disabled")
	}
}

func TestNewRBEClientForCheckout_CachemanReadConfigAutoDiscoveryAndOverrides(t *testing.T) {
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

	// 2. NewRBEClientForCheckout auto-discovers RBEInstance and RBEService from /read-config when checkout only sets ABFSCacheDir.
	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	checkout.RBEInstance = ""
	checkout.RBEService = ""

	rbeClient, err := project.NewRBEClientForCheckout(checkout)
	if err != nil {
		t.Fatalf("NewRBEClientForCheckout(auto-discover from /read-config) failed: %v", err)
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

	// 3. Explicit checkout.RBEInstance and checkout.RBEService override /read-config values.
	checkoutOverride := *checkout
	checkoutOverride.RBEInstance = "projects/override-rbe/instances/custom"
	checkoutOverride.RBEService = "custom-rbe.example.com:443"

	overrideClient, err := project.NewRBEClientForCheckout(&checkoutOverride)
	if err != nil {
		t.Fatalf("NewRBEClientForCheckout(explicit override) failed: %v", err)
	}
	liveOverride := overrideClient.(*project.LiveRBEClient)
	if liveOverride.InstanceName() != "projects/override-rbe/instances/custom" {
		t.Errorf("liveOverride.InstanceName() = %q, want %q", liveOverride.InstanceName(), "projects/override-rbe/instances/custom")
	}
	if liveOverride.BaseURL() != "https://custom-rbe.example.com:443" {
		t.Errorf("liveOverride.BaseURL() = %q, want %q", liveOverride.BaseURL(), "https://custom-rbe.example.com:443")
	}

	// Partial override: explicit RBEInstance with auto-discovered RBERemote from /read-config.
	checkoutPartial := *checkout
	checkoutPartial.RBEInstance = "projects/partial-override/instances/default"
	checkoutPartial.RBEService = ""
	partialClient, err := project.NewRBEClientForCheckout(&checkoutPartial)
	if err != nil {
		t.Fatalf("NewRBEClientForCheckout(partial override) failed: %v", err)
	}
	livePartial := partialClient.(*project.LiveRBEClient)
	if livePartial.InstanceName() != "projects/partial-override/instances/default" {
		t.Errorf("livePartial.InstanceName() = %q, want %q", livePartial.InstanceName(), "projects/partial-override/instances/default")
	}
	if livePartial.BaseURL() != strings.TrimRight(mockEnv.rbeServiceURL, "/") {
		t.Errorf("livePartial.BaseURL() = %q, want %q", livePartial.BaseURL(), strings.TrimRight(mockEnv.rbeServiceURL, "/"))
	}

	// 4. Error cases:
	// 4a. Missing ABFSCacheDir.
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{}); err == nil {
		t.Errorf("expected error when checkout.ABFSCacheDir is empty")
	}
	// 4b. Unreachable http.socket when RBEInstance/RBEService are not explicitly set.
	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{ABFSCacheDir: t.TempDir()}); err == nil {
		t.Errorf("expected error when http.socket is unreachable and RBE flags are unset")
	}
	// 4c. /read-config returns empty RBEInstance and RBERemote.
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

	if _, err := project.NewRBEClientForCheckout(&jiri.Checkout{ABFSCacheDir: emptyCfgDir}); err == nil {
		t.Fatalf("expected error when /read-config has empty RBEInstance and RBERemote")
	} else if !strings.Contains(err.Error(), "RBEInstance") || !strings.Contains(err.Error(), "RBERemote") {
		t.Errorf("expected error message to mention RBEInstance and RBERemote configuration, got: %v", err)
	}
}

func TestByteStreamProtoWireFieldNumbers(t *testing.T) {
	t.Parallel()

	// Per google/bytestream/bytestream.proto:
	//   message WriteRequest {
	//     string resource_name = 1;
	//     int64 write_offset = 2;
	//     bool finish_write = 3;
	//     bytes data = 10;
	//   }
	//   message ReadResponse {
	//     bytes data = 10;
	//   }
	// Field 10 with wire type 2 (length-delimited) has wire tag byte (10<<3)|2 = 0x52.
	payload := []byte("hello-bytestream-proto")
	writeMsg := project.MarshalByteStreamWriteRequest("", 1024, true, payload)
	// Expected wire bytes:
	// - field 2 (write_offset = 1024): tag 0x10, varint 0x80 0x08
	// - field 3 (finish_write = true): tag 0x18, varint 0x01
	// - field 10 (data): tag 0x52, length 22 (0x16), "hello-bytestream-proto"
	wantWritePrefix := []byte{0x10, 0x80, 0x08, 0x18, 0x01, 0x52, byte(len(payload))}
	if !bytes.HasPrefix(writeMsg, wantWritePrefix) {
		t.Fatalf("MarshalByteStreamWriteRequest wire bytes = %x, want prefix %x (field 10 tag 0x52 for data)", writeMsg, wantWritePrefix)
	}
	_, gotChunk, gotFinish, err := project.UnmarshalByteStreamWriteRequest(writeMsg)
	if err != nil {
		t.Fatalf("UnmarshalByteStreamWriteRequest failed: %v", err)
	}
	if !gotFinish || !bytes.Equal(gotChunk, payload) {
		t.Errorf("UnmarshalByteStreamWriteRequest = (%q, %v), want (%q, true)", gotChunk, gotFinish, payload)
	}

	readRespMsg := project.MarshalByteStreamReadResponse(payload)
	wantReadPrefix := []byte{0x52, byte(len(payload))}
	if !bytes.HasPrefix(readRespMsg, wantReadPrefix) {
		t.Fatalf("MarshalByteStreamReadResponse wire bytes = %x, want prefix %x (field 10 tag 0x52 for data)", readRespMsg, wantReadPrefix)
	}
	gotReadChunk, err := project.UnmarshalByteStreamReadResponse(readRespMsg)
	if err != nil {
		t.Fatalf("UnmarshalByteStreamReadResponse failed: %v", err)
	}
	if !bytes.Equal(gotReadChunk, payload) {
		t.Errorf("UnmarshalByteStreamReadResponse = %q, want %q", gotReadChunk, payload)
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

func TestBuildTreeAndFilePathsFromInstanceDir_CIPDSymlinkHandling(t *testing.T) {
	t.Parallel()

	instDir := t.TempDir()
	cipdCur := filepath.Join(instDir, ".cipd", "pkgs", "0", "_current")
	if err := os.MkdirAll(filepath.Join(cipdCur, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cipdCur, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	// Real shared library and intra-package SONAME symlink inside .cipd/pkgs/0/_current/lib.
	if err := os.WriteFile(filepath.Join(cipdCur, "lib", "libfoo.so.1"), []byte("elf-shared-lib"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libfoo.so.1", filepath.Join(cipdCur, "lib", "libfoo.so")); err != nil {
		t.Fatal(err)
	}
	// Real binary and intra-package symlink inside .cipd/pkgs/0/_current/bin.
	if err := os.WriteFile(filepath.Join(cipdCur, "bin", "tool-real"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tool-real", filepath.Join(cipdCur, "bin", "tool")); err != nil {
		t.Fatal(err)
	}

	// Top-level directory symlink <instDir>/lib -> .cipd/pkgs/0/_current/lib.
	if err := os.Symlink(filepath.Join(".cipd", "pkgs", "0", "_current", "lib"), filepath.Join(instDir, "lib")); err != nil {
		t.Fatal(err)
	}
	// Top-level bin directory with two .cipd symlinks: bin/tool-real and bin/tool.
	if err := os.MkdirAll(filepath.Join(instDir, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".cipd", "pkgs", "0", "_current", "bin", "tool-real"), filepath.Join(instDir, "bin", "tool-real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".cipd", "pkgs", "0", "_current", "bin", "tool"), filepath.Join(instDir, "bin", "tool")); err != nil {
		t.Fatal(err)
	}

	tree, _, err := project.BuildTreeAndFilePathsFromInstanceDir(instDir)
	if err != nil {
		t.Fatalf("BuildTreeAndFilePathsFromInstanceDir failed: %v", err)
	}

	var libDir, binDir *project.RBEDirectory
	for i := range tree.Root.Directories {
		switch tree.Root.Directories[i].Name {
		case "lib":
			libDir = &tree.Root.Directories[i]
		case "bin":
			binDir = &tree.Root.Directories[i]
		}
	}
	if libDir == nil || binDir == nil {
		t.Fatalf("expected both lib and bin directories in tree, got %+v", tree.Root.Directories)
	}
	if len(libDir.Files) != 1 || libDir.Files[0].Name != "libfoo.so.1" {
		t.Errorf("libDir.Files = %+v, want single regular file [libfoo.so.1]", libDir.Files)
	}
	if len(libDir.Symlinks) != 1 || libDir.Symlinks[0].Name != "libfoo.so" || libDir.Symlinks[0].Target != "libfoo.so.1" {
		t.Errorf("libDir.Symlinks = %+v, want [libfoo.so -> libfoo.so.1]", libDir.Symlinks)
	}
	if len(binDir.Files) != 1 || binDir.Files[0].Name != "tool-real" {
		t.Errorf("binDir.Files = %+v, want single regular file [tool-real]", binDir.Files)
	}
	if len(binDir.Symlinks) != 1 || binDir.Symlinks[0].Name != "tool" || binDir.Symlinks[0].Target != "tool-real" {
		t.Errorf("binDir.Symlinks = %+v, want [tool -> tool-real]", binDir.Symlinks)
	}

	// Broken .cipd/ symlink must fail rather than falling through into dir.Symlinks.
	if err := os.Symlink(filepath.Join("..", ".cipd", "pkgs", "0", "_current", "bin", "missing"), filepath.Join(instDir, "bin", "broken")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := project.BuildTreeAndFilePathsFromInstanceDir(instDir); err == nil {
		t.Fatalf("expected BuildTreeAndFilePathsFromInstanceDir to fail on broken .cipd symlink")
	}
}

func TestMaterializeRBETreeVirtual_CompositeOverlayAndXattrOrder(t *testing.T) {
	t.Parallel()

	destDir := t.TempDir()
	d1 := project.DigestBytes([]byte("payload-1"))
	d2 := project.DigestBytes([]byte("payload-2"))

	// Tree 1 creates a symlink "sub -> other_dir" and a non-empty directory "conflict/nested".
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

	// Tree 2 replaces symlink "sub" with a real directory "sub", replaces directory "conflict_file"
	// with a regular file, and replaces directory "conflict_sym" with a symlink.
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

func TestLiveRBEClient_GitObjectValidationAndSocketErrors(t *testing.T) {
	t.Parallel()

	abfsDir := t.TempDir()
	client := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		ABFSCacheDir: abfsDir,
	})

	// 1. 40-char path traversal string in GetGitObject must fail hex validation before reading disk.
	secretFile := filepath.Join(abfsDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0644); err != nil {
		t.Fatal(err)
	}
	// Construct a 40-char string containing path traversal characters.
	traversal := "../../secret.txt" + strings.Repeat("a", 40-len("../../secret.txt"))
	if _, _, err := client.GetGitObject(context.Background(), traversal); err == nil {
		t.Fatalf("expected GetGitObject to reject non-hex 40-char string %q", traversal)
	}

	// 2. PutGitObject must return an error if <abfsCacheDir>/socket exists on disk but fails to dial.
	deadSock := filepath.Join(abfsDir, "socket")
	if err := os.WriteFile(deadSock, []byte("not-a-listening-socket"), 0644); err != nil {
		t.Fatal(err)
	}
	reqObj, fromHash := project.SynthesizeABFSMapKey("fuchsia/pkg", "inst1")
	if err := client.PutGitObject(context.Background(), fromHash, reqObj); err == nil {
		t.Fatalf("expected PutGitObject to return an error when binary socket dial fails")
	}
	_ = os.Remove(deadSock)

	// 3. AddMapResult must return an error when /sync/wait returns 408 Request Timeout.
	cmDir, err := os.MkdirTemp("", "jiri-cm-408-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cmDir) })
	httpLn, err := net.Listen("unix", filepath.Join(cmDir, "http.socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpLn.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("/new-map", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/sync/wait", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "sync timed out", http.StatusRequestTimeout)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(httpLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	cmClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		ABFSCacheDir: cmDir,
	})
	if err := cmClient.AddMapResult(context.Background(), fromHash, fromHash); err == nil {
		t.Fatalf("expected AddMapResult to fail when /sync/wait returns HTTP 408 Request Timeout")
	}
}

func TestLiveRBEClient_GRPCFramingBatchingAndByteStream(t *testing.T) {
	t.Parallel()

	sampleDigest := project.DigestBytes([]byte("hello"))

	// 1. 0-frame HTTP 200 response must fail unary RPCs.
	zeroFrameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
	}))
	t.Cleanup(zeroFrameSrv.Close)
	zeroFrameClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      zeroFrameSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   zeroFrameSrv.Client(),
	})
	if _, err := zeroFrameClient.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err == nil {
		t.Fatalf("expected FindMissingBlobs to fail on 0-frame HTTP 200 response")
	}

	// 2. Missing Grpc-Status header/trailer must fail.
	noStatusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc+proto")
		var hdr [5]byte
		_, _ = w.Write(hdr[:])
	}))
	t.Cleanup(noStatusSrv.Close)
	noStatusClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      noStatusSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   noStatusSrv.Client(),
	})
	if _, err := noStatusClient.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err == nil {
		t.Fatalf("expected FindMissingBlobs to fail when Grpc-Status is missing")
	}

	// 3. BatchUpdateBlobs and BatchReadBlobs must cap batch count at <= 1000 blobs per RPC.
	var updateBatches atomic.Int64
	var readBatches atomic.Int64
	batchStore := make(map[project.RBEDigest][]byte)
	var batchMu sync.Mutex
	batchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hdr [5]byte
		if _, err := io.ReadFull(r.Body, hdr[:]); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		length := binary.BigEndian.Uint32(hdr[1:5])
		msg := make([]byte, length)
		if _, err := io.ReadFull(r.Body, msg); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		switch r.URL.Path {
		case "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs":
			updateBatches.Add(1)
			blobs, err := project.UnmarshalBatchUpdateBlobsRequest(msg)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var digests []project.RBEDigest
			batchMu.Lock()
			for d, b := range blobs {
				batchStore[d] = b
				digests = append(digests, d)
			}
			batchMu.Unlock()
			resp := project.MarshalBatchUpdateBlobsResponse(digests)
			var outHdr [5]byte
			binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(resp)))
			_, _ = w.Write(outHdr[:])
			_, _ = w.Write(resp)
		case "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs":
			readBatches.Add(1)
			digests, err := project.UnmarshalBatchReadBlobsRequest(msg)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			found := make(map[project.RBEDigest][]byte, len(digests))
			batchMu.Lock()
			for _, d := range digests {
				found[d] = batchStore[d]
			}
			batchMu.Unlock()
			resp := project.MarshalBatchReadBlobsResponse(found)
			var outHdr [5]byte
			binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(resp)))
			_, _ = w.Write(outHdr[:])
			_, _ = w.Write(resp)
		}
	}))
	t.Cleanup(batchSrv.Close)

	batchClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      batchSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   batchSrv.Client(),
	})

	manyBlobs := make(map[project.RBEDigest][]byte, 1050)
	manyDigests := make([]project.RBEDigest, 0, 1050)
	for i := range 1050 {
		b := fmt.Appendf(nil, "tiny-%d", i)
		d := project.DigestBytes(b)
		manyBlobs[d] = b
		manyDigests = append(manyDigests, d)
	}
	if err := batchClient.BatchUpdateBlobs(context.Background(), manyBlobs); err != nil {
		t.Fatalf("BatchUpdateBlobs(1050 blobs) failed: %v", err)
	}
	if got := updateBatches.Load(); got < 2 {
		t.Errorf("BatchUpdateBlobs RPC count = %d, want >= 2 for 1050 blobs", got)
	}
	if _, err := batchClient.BatchReadBlobs(context.Background(), manyDigests); err != nil {
		t.Fatalf("BatchReadBlobs(1050 blobs) failed: %v", err)
	}
	if got := readBatches.Load(); got < 2 {
		t.Errorf("BatchReadBlobs RPC count = %d, want >= 2 for 1050 blobs", got)
	}

	// 4. ByteStream.Write must verify WriteResponse.committed_size == d.SizeBytes.
	badCommitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		resp := project.MarshalByteStreamWriteResponse(123) // wrong committed_size
		var outHdr [5]byte
		binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(resp)))
		_, _ = w.Write(outHdr[:])
		_, _ = w.Write(resp)
	}))
	t.Cleanup(badCommitSrv.Close)
	badCommitClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      badCommitSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   badCommitSrv.Client(),
	})
	largeData := bytes.Repeat([]byte("x"), 2*1024*1024+16)
	largeDigest := project.DigestBytes(largeData)
	if err := badCommitClient.BatchUpdateBlobs(context.Background(), map[project.RBEDigest][]byte{
		largeDigest: largeData,
	}); err == nil {
		t.Fatalf("expected ByteStream.Write to fail when committed_size != d.SizeBytes")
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

	// Write a stamp file whose casfs_aris field has a non-map JSON type ("skipped-for-match").
	// Full ReadData() must fail to unmarshal CasfsARIs, whereas MatchesDestinationMode must
	// only unmarshal the lightweight header and succeed without allocating CasfsARIs.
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

	// 1. Chained symlinks: d1/d2/up -> ../.. and d1/d2/escape -> up/../..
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
		t.Errorf("expected RBETree.Validate() to reject chained symlinks escaping root (d1/d2/up -> ../.., d1/d2/escape -> up/../..)")
	}

	// 2. Intermediate directory symlink + chained escape: sub_link -> d1/d2, root_escape -> sub_link/up/..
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

	// 3. Symlink cycle: a -> b, b -> a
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

func TestBuildTreeAndFilePathsFromInstanceDir_NestedAndMultiHopCIPDSymlinksAndValidate(t *testing.T) {
	t.Parallel()

	instDir := t.TempDir()
	cipdSub := filepath.Join(instDir, ".cipd", "pkgs", "0", "_current", "sub")
	cipdRealBin := filepath.Join(instDir, ".cipd", "pkgs", "0", "real_inst", "bin")
	cipdCurBin := filepath.Join(instDir, ".cipd", "pkgs", "0", "_current", "bin")
	if err := os.MkdirAll(cipdSub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cipdRealBin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cipdCurBin, 0755); err != nil {
		t.Fatal(err)
	}

	// Real file inside .cipd/pkgs/0/_current/sub/real.txt, plus a nested .cipd symlink
	// inside that directory and an intra-package symlink.
	if err := os.WriteFile(filepath.Join(cipdSub, "real.txt"), []byte("real-sub-content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "..", "..", ".cipd", "pkgs", "0", "_current", "sub", "real.txt"), filepath.Join(cipdSub, "nested_cipd_sym.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(cipdSub, "intra_sym.txt")); err != nil {
		t.Fatal(err)
	}
	// Top-level directory symlink <instDir>/sub -> .cipd/pkgs/0/_current/sub.
	if err := os.Symlink(filepath.Join(".cipd", "pkgs", "0", "_current", "sub"), filepath.Join(instDir, "sub")); err != nil {
		t.Fatal(err)
	}

	// Multi-hop .cipd symlink: <instDir>/bin/tool -> ../.cipd/pkgs/0/_current/bin/tool_hop
	// -> ../../real_inst/bin/tool_final (regular executable file).
	if err := os.WriteFile(filepath.Join(cipdRealBin, "tool_final"), []byte("#!/bin/sh\necho ok\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "real_inst", "bin", "tool_final"), filepath.Join(cipdCurBin, "tool_hop")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(instDir, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", ".cipd", "pkgs", "0", "_current", "bin", "tool_hop"), filepath.Join(instDir, "bin", "tool")); err != nil {
		t.Fatal(err)
	}

	tree, _, err := project.BuildTreeAndFilePathsFromInstanceDir(instDir)
	if err != nil {
		t.Fatalf("BuildTreeAndFilePathsFromInstanceDir failed: %v", err)
	}

	var subDir, binDir *project.RBEDirectory
	for i := range tree.Root.Directories {
		switch tree.Root.Directories[i].Name {
		case "sub":
			subDir = &tree.Root.Directories[i]
		case "bin":
			binDir = &tree.Root.Directories[i]
		}
	}
	if subDir == nil || binDir == nil {
		t.Fatalf("expected sub and bin directories in tree, got %+v", tree.Root.Directories)
	}
	if len(subDir.Files) != 2 {
		t.Errorf("expected 2 dereferenced files in subDir (nested_cipd_sym.txt and real.txt), got files=%+v symlinks=%+v", subDir.Files, subDir.Symlinks)
	}
	if len(subDir.Symlinks) != 1 || subDir.Symlinks[0].Name != "intra_sym.txt" || subDir.Symlinks[0].Target != "real.txt" {
		t.Errorf("expected intra_sym.txt -> real.txt in subDir.Symlinks, got %+v", subDir.Symlinks)
	}
	if len(binDir.Files) != 1 || binDir.Files[0].Name != "tool" || !binDir.Files[0].IsExecutable {
		t.Errorf("expected multi-hop .cipd symlink bin/tool to resolve to executable RBEFileNode, got files=%+v symlinks=%+v", binDir.Files, binDir.Symlinks)
	}

	// Verify BuildTreeAndFilePathsFromInstanceDir invokes tree.Validate() and rejects escaping symlinks.
	escapeDir := t.TempDir()
	if err := os.Symlink("../outside", filepath.Join(escapeDir, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := project.BuildTreeAndFilePathsFromInstanceDir(escapeDir); err == nil {
		t.Errorf("expected BuildTreeAndFilePathsFromInstanceDir to call tree.Validate() and reject escaping symlink")
	}
}

func TestResolveTreeDigestViaABFSMaps_BackwardScanAndDigestValidation(t *testing.T) {
	t.Parallel()

	// 1. DecodeRBEResultGitBlob must validate hex characters on the digest hash.
	upperPayload := "cipd-rbe-tree:v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA:128"
	if _, err := project.DecodeRBEResultGitBlob([]byte(upperPayload)); err == nil {
		t.Errorf("expected DecodeRBEResultGitBlob to reject uppercase SHA-256 hash")
	}

	// 2. ResolveTreeDigestViaABFSMaps must iterate backwards across candidate toHashes
	// and skip malformed trailing entries.
	validDigest := project.RBEDigest{
		Hash:      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		SizeBytes: 512,
	}
	validObj, validToHash := project.EncodeRBEResultGitBlob(validDigest)
	malformedObj := []byte("blob 13\x00not-a-rbe-tree")
	sum := sha1.Sum(malformedObj)
	malformedToHash := hex.EncodeToString(sum[:])

	fakeClient := &fakeABFSMapClientForScan{
		toHashes: []string{validToHash, malformedToHash},
		blobs: map[string][]byte{
			validToHash:     validObj,
			malformedToHash: malformedObj,
		},
	}
	gotDigest, found, err := project.ResolveTreeDigestViaABFSMaps(context.Background(), fakeClient, "fuchsia/pkg", "inst-1")
	if err != nil || !found {
		t.Fatalf("expected ResolveTreeDigestViaABFSMaps to fall back to earlier valid toHash, got found=%v err=%v", found, err)
	}
	if gotDigest != validDigest {
		t.Errorf("gotDigest = %v, want %v", gotDigest, validDigest)
	}
}

type fakeABFSMapClientForScan struct {
	toHashes []string
	blobs    map[string][]byte
}

func (f *fakeABFSMapClientForScan) PutGitObject(context.Context, string, []byte) error { return nil }
func (f *fakeABFSMapClientForScan) AddMapResult(context.Context, string, string) error { return nil }
func (f *fakeABFSMapClientForScan) MapResults(context.Context, string) ([]string, error) {
	return f.toHashes, nil
}
func (f *fakeABFSMapClientForScan) GetGitObject(_ context.Context, sha1Hex string) ([]byte, bool, error) {
	b, ok := f.blobs[sha1Hex]
	return b, ok, nil
}

func TestLiveRBEClient_PutGitObjectRequiresSocketAndGetGitObjectVerifiesSHA1(t *testing.T) {
	t.Parallel()

	// 1. PutGitObject must return an error when <abfsCacheDir>/socket does not exist.
	missingSockDir := t.TempDir()
	missingSockClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		ABFSCacheDir: missingSockDir,
	})
	reqObj, fromHash := project.SynthesizeABFSMapKey("fuchsia/pkg", "inst-missing-sock")
	if err := missingSockClient.PutGitObject(context.Background(), fromHash, reqObj); err == nil {
		t.Fatalf("expected PutGitObject to fail when <abfsCacheDir>/socket does not exist")
	}

	// 2. GetGitObject must detect a corrupted local blob file, fall through to FetchBlob
	// over <abfsCacheDir>/socket, and verify the fetched blob's SHA-1 and response count.
	cmDir, err := os.MkdirTemp("", "jiri-cm-sha1-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cmDir) })

	_, rawPayload, _ := bytes.Cut(reqObj, []byte{0})
	blobPath := filepath.Join(cmDir, "blobs", fromHash[:3], fromHash[3:])
	if err := os.MkdirAll(filepath.Dir(blobPath), 0755); err != nil {
		t.Fatal(err)
	}
	// Write corrupted bytes to local disk cache.
	if err := os.WriteFile(blobPath, []byte("corrupted-local-bytes"), 0644); err != nil {
		t.Fatal(err)
	}

	var fetchCalls atomic.Int32
	var injectBadCount atomic.Bool
	var injectCorruptFetch atomic.Bool

	binLn, err := net.Listen("unix", filepath.Join(cmDir, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binLn.Close() })
	go func() {
		for {
			conn, err := binLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req [25]byte
				if _, err := io.ReadFull(c, req[:]); err != nil {
					return
				}
				fetchCalls.Add(1)
				var resp [6]byte
				resp[0] = 0x02
				count := uint32(1)
				if injectBadCount.Load() {
					count = 2
				}
				binary.LittleEndian.PutUint32(resp[1:5], count)
				resp[5] = 0x01
				if injectCorruptFetch.Load() {
					_ = os.WriteFile(blobPath, []byte("still-corrupted"), 0644)
				} else {
					_ = os.WriteFile(blobPath, rawPayload, 0644)
				}
				_, _ = c.Write(resp[:])
			}(conn)
		}
	}()

	cmClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		ABFSCacheDir: cmDir,
	})
	gotData, ok, err := cmClient.GetGitObject(context.Background(), fromHash)
	if err != nil || !ok {
		t.Fatalf("expected GetGitObject to recover from corrupt local file via FetchBlob, got ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(gotData, rawPayload) {
		t.Errorf("gotData = %q, want %q", gotData, rawPayload)
	}
	if fetchCalls.Load() != 1 {
		t.Errorf("fetchCalls = %d, want 1", fetchCalls.Load())
	}

	// Corrupt local file again and test bad response count (resp[1:5] != 1).
	_ = os.WriteFile(blobPath, []byte("corrupt-again"), 0644)
	injectBadCount.Store(true)
	if _, _, err := cmClient.GetGitObject(context.Background(), fromHash); err == nil {
		t.Errorf("expected GetGitObject to fail when FetchBlob response count != 1")
	}
	injectBadCount.Store(false)

	// Corrupt local file again and test post-FetchBlob SHA-1 mismatch.
	_ = os.WriteFile(blobPath, []byte("corrupt-again"), 0644)
	injectCorruptFetch.Store(true)
	if _, _, err := cmClient.GetGitObject(context.Background(), fromHash); err == nil {
		t.Errorf("expected GetGitObject to fail when post-FetchBlob file on disk has mismatched SHA-1")
	}
}

func TestLiveRBEClient_TokenRetryAndByteStreamBoundsAndDigestValidation(t *testing.T) {
	t.Parallel()

	sampleData := []byte("auth-retry-blob")
	sampleDigest := project.DigestBytes(sampleData)
	otherData := []byte("other-blob")
	otherDigest := project.DigestBytes(otherData)

	// 1. Retry once with fresh token on HTTP 401 and gRPC status 16 (Unauthenticated).
	var tokenSeq atomic.Int32
	var rpcAttempts atomic.Int32
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := rpcAttempts.Add(1)
		authHdr := r.Header.Get("Authorization")
		if attempt == 1 || authHdr == "Bearer stale-token-1" {
			// Return gRPC status 16 Unauthenticated on first attempt.
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Grpc-Status", "16")
			w.Header().Set("Grpc-Message", "token expired")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		var outHdr [5]byte
		_, _ = w.Write(outHdr[:])
	}))
	t.Cleanup(authSrv.Close)

	authClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      authSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   authSrv.Client(),
		TokenSource: func(context.Context) (string, error) {
			n := tokenSeq.Add(1)
			return fmt.Sprintf("stale-token-%d", n), nil
		},
	})
	if _, err := authClient.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
		t.Fatalf("expected FindMissingBlobs to retry once on gRPC status 16 and succeed, got: %v", err)
	}
	if rpcAttempts.Load() != 2 {
		t.Errorf("expected 2 RPC attempts on gRPC 16 retry, got %d", rpcAttempts.Load())
	}

	// 2. ByteStream.Read must abort if server streams more bytes than d.SizeBytes.
	largeDigest := project.RBEDigest{
		Hash:      sampleDigest.Hash,
		SizeBytes: 3 * 1024 * 1024,
	}
	overflowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		// Stream 2 chunks of 2 MiB each (4 MiB > 3 MiB declared SizeBytes).
		chunk := project.MarshalByteStreamReadResponse(bytes.Repeat([]byte("a"), 2*1024*1024))
		for range 2 {
			var outHdr [5]byte
			binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(chunk)))
			_, _ = w.Write(outHdr[:])
			_, _ = w.Write(chunk)
		}
	}))
	t.Cleanup(overflowSrv.Close)
	overflowClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      overflowSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   overflowSrv.Client(),
	})
	if _, err := overflowClient.BatchReadBlobs(context.Background(), []project.RBEDigest{largeDigest}); err == nil {
		t.Fatalf("expected BatchReadBlobs / byteStreamRead to reject stream exceeding d.SizeBytes")
	}

	// 3. UnmarshalRBEDigest, FindMissingBlobs, and BatchReadBlobs must validate digests and deduplicate.
	badDigest := project.RBEDigest{Hash: "invalid-hash", SizeBytes: -5}
	if _, err := project.UnmarshalRBEDigest(badDigest.MarshalProto()); err == nil {
		t.Errorf("expected UnmarshalRBEDigest to reject invalid digest")
	}
	if _, err := authClient.FindMissingBlobs(context.Background(), []project.RBEDigest{badDigest}); err == nil {
		t.Errorf("expected FindMissingBlobs to reject invalid digest")
	}
	if _, err := authClient.BatchReadBlobs(context.Background(), []project.RBEDigest{badDigest}); err == nil {
		t.Errorf("expected BatchReadBlobs to reject invalid digest")
	}

	// 4. BatchUpdateBlobs must reject responses that acknowledge the wrong digest or duplicate digests.
	wrongAckSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		// Acknowledge otherDigest twice instead of sampleDigest + otherDigest.
		resp := project.MarshalBatchUpdateBlobsResponse([]project.RBEDigest{otherDigest, otherDigest})
		var outHdr [5]byte
		binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(resp)))
		_, _ = w.Write(outHdr[:])
		_, _ = w.Write(resp)
	}))
	t.Cleanup(wrongAckSrv.Close)
	wrongAckClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      wrongAckSrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   wrongAckSrv.Client(),
	})
	if err := wrongAckClient.BatchUpdateBlobs(context.Background(), map[project.RBEDigest][]byte{
		sampleDigest: sampleData,
		otherDigest:  otherData,
	}); err == nil {
		t.Fatalf("expected BatchUpdateBlobs to reject duplicate/mismatched digest acknowledgements")
	}

	// 5. Short-lived ADC token (expires_in: 45 <= 300) must not be cached for 50 minutes (3000s).
	var oauthCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := oauthCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token": "short-adc-%d", "expires_in": 45}`, n)
	}))
	t.Cleanup(oauthSrv.Close)
	restoreOAuth := project.SetGoogleOAuthTokenURLForTest(oauthSrv.URL)
	defer restoreOAuth()

	adcFile := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(adcFile, []byte(`{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":"rtok"}`), 0600); err != nil {
		t.Fatal(err)
	}
	prevADC := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	_ = os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcFile)
	defer func() { _ = os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", prevADC) }()

	// Use a https:// BaseURL (pointing at a TLS test server or intercepted by HTTPClient) so defaultTokenSource runs.
	var seenTokens []string
	var seenMu sync.Mutex
	adcRBESrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		seenTokens = append(seenTokens, r.Header.Get("Authorization"))
		seenMu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc+proto")
		w.Header().Set("Grpc-Status", "0")
		var outHdr [5]byte
		_, _ = w.Write(outHdr[:])
	}))
	t.Cleanup(adcRBESrv.Close)

	adcClient := project.NewLiveRBEClient(project.LiveRBEClientOptions{
		InstanceName: "projects/test/instances/default",
		BaseURL:      adcRBESrv.URL,
		ABFSCacheDir: t.TempDir(),
		HTTPClient:   adcRBESrv.Client(),
	})
	for range 2 {
		if _, err := adcClient.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
			t.Fatalf("adcClient.FindMissingBlobs failed: %v", err)
		}
	}
	if oauthCalls.Load() < 2 {
		t.Errorf("expected short-lived ADC token (expires_in=45s) to be refreshed on second call instead of cached for 50m, oauthCalls=%d", oauthCalls.Load())
	}
}

func TestBuildTreeAndEnsureDestinationViaRBE_DereferencesCIPDInternalSymlinksAndRejectsStaleCIPDSymlinkTrees(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	mockEnv := startMockRBECasfsEnv(t)

	inst := project.PackageCacheInstance{
		Name:       "infra/python/wheels/protobuf-py3",
		Version:    "version:6.33.0",
		InstanceID: "cutiHuc7faTiBiWvoTtbsp9AHAaErwYjxnmf4Gm90OAC",
	}

	// 1. Seed a stale RBETree in RBE CAS + abfs-maps that recorded a dangling .cipd/pkgs/0/_current/ symlink.
	staleTree := &project.RBETree{
		Root: project.RBEDirectory{
			Symlinks: []project.RBESymlinkNode{{
				Name:   "protobuf-6.33.0-py3-none-any.whl",
				Target: ".cipd/pkgs/0/_current/protobuf-6.33.0-py3-none-any.whl",
			}},
		},
	}
	staleBytes := staleTree.MarshalJSONBytes()
	staleDigest := project.DigestBytes(staleBytes)
	if err := mockEnv.client.BatchUpdateBlobs(ctx, map[project.RBEDigest][]byte{staleDigest: staleBytes}); err != nil {
		t.Fatalf("BatchUpdateBlobs stale tree failed: %v", err)
	}
	if err := project.RecordTreeDigestViaABFSMaps(ctx, mockEnv.client, inst.Name, inst.InstanceID, staleDigest); err != nil {
		t.Fatalf("RecordTreeDigestViaABFSMaps stale tree failed: %v", err)
	}

	// 2. EnsureDestinationViaRBE must reject the stale .cipd/ symlink tree as a cache miss,
	// invoke fetchInstance (which simulates CIPD symlink install mode into .cipd/pkgs/0/_current/),
	// dereference the .cipd/ symlinks into real RBEFileNodes, and materialize 0-byte casfs.ari_size files.
	wsRoot := t.TempDir()
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/third_party/protobuf-py3-wheel",
		Instances: []project.PackageCacheInstance{inst},
	}
	wheelContent := []byte("PK\x03\x04fake-wheel-payload")
	wantDigest := project.DigestBytes(wheelContent)

	var recordedXattrs = make(map[string]string)
	setXattr := func(path, attr string, data []byte) error {
		rel, _ := filepath.Rel(filepath.Join(wsRoot, dest.RelPath), path)
		recordedXattrs[filepath.ToSlash(rel)+":"+attr] = string(data)
		return nil
	}

	hits, misses, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		pkgSlotDir := filepath.Join(destDir, ".cipd", "pkgs", "0", inst.InstanceID)
		if err := os.MkdirAll(filepath.Join(pkgSlotDir, ".versions"), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(pkgSlotDir, "protobuf-6.33.0-py3-none-any.whl"), wheelContent, 0644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(pkgSlotDir, ".versions", "protobuf.cipd_version"), []byte("{}"), 0644); err != nil {
			return err
		}
		if err := os.Symlink(inst.InstanceID, filepath.Join(destDir, ".cipd", "pkgs", "0", "_current")); err != nil {
			return err
		}
		if err := os.Symlink(".cipd/pkgs/0/_current/protobuf-6.33.0-py3-none-any.whl", filepath.Join(destDir, "protobuf-6.33.0-py3-none-any.whl")); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(destDir, ".versions"), 0755); err != nil {
			return err
		}
		return os.Symlink("../.cipd/pkgs/0/_current/.versions/protobuf.cipd_version", filepath.Join(destDir, ".versions", "protobuf.cipd_version"))
	}, setXattr, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}
	if hits != 0 || misses != 1 {
		t.Fatalf("EnsureDestinationViaRBE (hits, misses) = (%d, %d), want (0, 1)", hits, misses)
	}

	wheelPath := filepath.Join(wsRoot, dest.RelPath, "protobuf-6.33.0-py3-none-any.whl")
	fi, err := os.Lstat(wheelPath)
	if err != nil {
		t.Fatalf("Lstat(%s) failed: %v", wheelPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected %s to be a regular virtualized file, got symlink", wheelPath)
	}
	wantARI := fmt.Sprintf("rbe:%s:%d:%d", wantDigest.Hash, wantDigest.SizeBytes, wantDigest.SizeBytes)
	if got := recordedXattrs["protobuf-6.33.0-py3-none-any.whl:"+project.CasfsARISizeXattr]; got != wantARI {
		t.Errorf("casfs.ari_size = %q, want %q", got, wantARI)
	}
}

type faultInjectingRBEClient struct {
	project.RBEClient
	failGetGitObject   bool
	failBatchReadBlobs bool
}

func (f *faultInjectingRBEClient) GetGitObject(ctx context.Context, sha1Hex string) ([]byte, bool, error) {
	if f.failGetGitObject {
		return nil, false, fmt.Errorf("injected GetGitObject transport failure")
	}
	return f.RBEClient.GetGitObject(ctx, sha1Hex)
}

func (f *faultInjectingRBEClient) BatchReadBlobs(ctx context.Context, digests []project.RBEDigest) (map[project.RBEDigest][]byte, error) {
	if f.failBatchReadBlobs {
		return nil, fmt.Errorf("injected BatchReadBlobs transport failure")
	}
	return f.RBEClient.BatchReadBlobs(ctx, digests)
}

func TestEnsureDestinationViaRBE_TransportErrorDoesNotWipeDestAndReadOnlyDirCleanup(t *testing.T) {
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

	// 1. Unpack a read-only (0555) directory inside fetchInstance; verify seedLocalARICache
	// succeeds and tmpInstDir inside <abfsCacheDir>/tmp is completely removed.
	noopXattr := func(string, string, []byte) error { return nil }
	_, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		roSub := filepath.Join(destDir, "ro_subdir")
		if err := os.MkdirAll(roSub, 0755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(roSub, "lib.a"), []byte("archive-bytes"), 0444); err != nil {
			return err
		}
		return os.Chmod(roSub, 0555)
	}, noopXattr, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE with 0555 subdirectory failed: %v", err)
	}

	tmpDir := filepath.Join(mockEnv.abfsCacheDir, "tmp")
	if entries, err := os.ReadDir(tmpDir); err == nil && len(entries) > 0 {
		t.Errorf("expected <abfsCacheDir>/tmp to have 0 leaked directories after 0555 unpack, got %d (%v)", len(entries), entries[0].Name())
	}

	// 2. Backdate stamp to trigger 7-day TTL refresh and inject a transport error in GetGitObject.
	// EnsureDestinationViaRBE must return the transport error and NOT wipe destDir or fall back to CIPD.
	stamp := dest.Stamp(wsRoot)
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(stamp.Path(), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	faultClient := &faultInjectingRBEClient{
		RBEClient:        mockEnv.client,
		failGetGitObject: true,
	}
	cipdCalled := false
	_, _, err = project.EnsureDestinationViaRBE(ctx, wsRoot, dest, faultClient, func(_ context.Context, _ project.PackageCacheInstance, _ string, _ uint) error {
		cipdCalled = true
		return fmt.Errorf("unexpected CIPD fallback on transport error")
	}, noopXattr, 5, 7*24*time.Hour)
	if err == nil {
		t.Fatalf("expected EnsureDestinationViaRBE to return transport error from GetGitObject during TTL refresh")
	}
	if cipdCalled {
		t.Errorf("expected EnsureDestinationViaRBE not to fall back to CIPD on GetGitObject transport error")
	}
	if _, statErr := os.Lstat(filepath.Join(wsRoot, dest.RelPath, "ro_subdir", "lib.a")); statErr != nil {
		t.Errorf("expected existing destination files to remain intact on transport error, got %v", statErr)
	}

	// 3. Roll to version 2 where both RBE and CIPD fail: existing version 1 files on disk must NOT be wiped before fetch succeeds.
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
	}, noopXattr, 5, 7*24*time.Hour)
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

	parentDestV1 := project.WorkspaceDestination{
		RelPath: "prebuilt/parent",
		Instances: []project.PackageCacheInstance{{
			Name:       "fuchsia/parent",
			InstanceID: "iid-parent-v1-00000000000000000000000001",
		}},
	}
	childDest := project.WorkspaceDestination{
		RelPath: "prebuilt/parent/child",
		Instances: []project.PackageCacheInstance{{
			Name:       "fuchsia/child",
			InstanceID: "iid-child-v1-000000000000000000000000001",
		}},
	}

	fetcher := func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		return os.WriteFile(filepath.Join(destDir, "file.txt"), []byte(inst.InstanceID), 0644)
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, parentDestV1, mockEnv.client, fetcher, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, childDest, mockEnv.client, fetcher, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}

	// Now re-materialize only parentDest (rolling to v2). prebuilt/parent/child must remain intact!
	parentDestV2 := project.WorkspaceDestination{
		RelPath: "prebuilt/parent",
		Instances: []project.PackageCacheInstance{{
			Name:       "fuchsia/parent",
			InstanceID: "iid-parent-v2-00000000000000000000000002",
		}},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, parentDestV2, mockEnv.client, fetcher, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wsRoot, "prebuilt", "parent", "child", "file.txt")); err != nil {
		t.Errorf("expected nested child destination file prebuilt/parent/child/file.txt to survive parent re-materialization, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(wsRoot, "prebuilt", "parent", "child", project.CacheStampFileName)); err != nil {
		t.Errorf("expected nested child destination stamp to survive parent re-materialization, got %v", err)
	}

	// Test composite destination where Package 1 creates regular file "entry" and Package 2 overwrites "entry" with a symlink.
	compDest := project.WorkspaceDestination{
		RelPath: "prebuilt/composite",
		Instances: []project.PackageCacheInstance{
			{Name: "fuchsia/comp1", InstanceID: "iid-comp1-000000000000000000000000000001"},
			{Name: "fuchsia/comp2", InstanceID: "iid-comp2-000000000000000000000000000002"},
		},
	}
	_, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, compDest, mockEnv.client, func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		if strings.HasSuffix(inst.Name, "comp1") {
			return os.WriteFile(filepath.Join(destDir, "entry"), []byte("pkg1-file"), 0644)
		}
		if err := os.WriteFile(filepath.Join(destDir, "real_target"), []byte("pkg2-target"), 0644); err != nil {
			return err
		}
		return os.Symlink("real_target", filepath.Join(destDir, "entry"))
	}, noopXattr, 5, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("EnsureDestinationViaRBE(compDest) failed: %v", err)
	}
	stampBytes, err := os.ReadFile(compDest.Stamp(wsRoot).Path())
	if err != nil {
		t.Fatal(err)
	}
	var stampData struct {
		CasfsARIs map[string]string `json:"casfs_aris"`
	}
	if err := json.Unmarshal(stampBytes, &stampData); err != nil {
		t.Fatal(err)
	}
	if _, exists := stampData.CasfsARIs["entry"]; exists {
		t.Errorf("expected overwritten symlink 'entry' to be pruned from casfs_aris, got %v", stampData.CasfsARIs)
	}
	if _, exists := stampData.CasfsARIs["real_target"]; !exists {
		t.Errorf("expected 'real_target' in casfs_aris, got %v", stampData.CasfsARIs)
	}
}

type orderRecordingRBEClient struct {
	project.RBEClient
	abfsCacheDir      string
	batchReadErr      error
	ariExistsAtRecord atomic.Bool
}

func (c *orderRecordingRBEClient) ABFSCacheDir() string {
	return c.abfsCacheDir
}

func (c *orderRecordingRBEClient) BatchReadBlobs(ctx context.Context, digests []project.RBEDigest) (map[project.RBEDigest][]byte, error) {
	if c.batchReadErr != nil {
		return nil, c.batchReadErr
	}
	return c.RBEClient.BatchReadBlobs(ctx, digests)
}

func (c *orderRecordingRBEClient) AddMapResult(ctx context.Context, fromSHA1Hex, toSHA1Hex string) error {
	// Check whether <abfsCacheDir>/aris is already populated BEFORE AddMapResult is called.
	entries, err := os.ReadDir(filepath.Join(c.abfsCacheDir, "aris"))
	if err == nil && len(entries) > 0 {
		c.ariExistsAtRecord.Store(true)
	}
	return c.RBEClient.AddMapResult(ctx, fromSHA1Hex, toSHA1Hex)
}

func TestEnsureDestinationViaRBE_Round2ReviewFixes(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	mockEnv := startMockRBECasfsEnv(t)
	wsRoot := t.TempDir()
	noopXattr := func(string, string, []byte) error { return nil }

	// 1. DefaultCIPDInstanceFetcher ensure file must include $VerifiedPlatform lines for cipd.DefaultPlatforms().
	ensureContent := project.BuildDefaultCIPDInstanceEnsureContent(project.PackageCacheInstance{
		Name:       "fuchsia/tools/jq/${platform}",
		InstanceID: "iid-jq-plat-0000000000000000000000000001",
	}, true)
	if !strings.Contains(ensureContent, "$VerifiedPlatform linux-amd64\n") || !strings.Contains(ensureContent, "$VerifiedPlatform mac-amd64\n") {
		t.Errorf("expected DefaultCIPDInstanceFetcher ensure content to include $VerifiedPlatform directives, got:\n%s", ensureContent)
	}

	// 2. populateInstanceTreeFromCIPD must seed <abfsCacheDir>/aris with mode 0444 BEFORE calling AddMapResult.
	inst := project.PackageCacheInstance{
		Name:       "fuchsia/tools/order_check/linux-amd64",
		InstanceID: "iid-order-check-000000000000000000000001",
	}
	dest := project.WorkspaceDestination{
		RelPath:   "prebuilt/tools/order_check",
		Instances: []project.PackageCacheInstance{inst},
	}
	freshCacheDir := t.TempDir()
	recClient := &orderRecordingRBEClient{
		RBEClient:    mockEnv.client,
		abfsCacheDir: freshCacheDir,
	}
	payload := []byte("immutable-ari-payload")
	payloadDigest := project.DigestBytes(payload)
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, recClient, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		return os.WriteFile(filepath.Join(destDir, "tool"), payload, 0755)
	}, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}
	if !recClient.ariExistsAtRecord.Load() {
		t.Errorf("expected seedLocalARICache to populate <abfsCacheDir>/aris BEFORE RecordTreeDigestViaABFSMaps (AddMapResult)")
	}
	ariPath := project.ABFSARICachePath(freshCacheDir, payloadDigest)
	if fi, err := os.Stat(ariPath); err != nil {
		t.Fatalf("expected ARI file %s to exist: %v", ariPath, err)
	} else if fi.Mode().Perm() != 0444 {
		t.Errorf("ARI file mode = %04o, want 0444", fi.Mode().Perm())
	}

	// 3. Warm fast-path must recreate missing 0-byte empty ARI file in <abfsCacheDir>/aris.
	emptyARIPath := project.ABFSARICachePath(freshCacheDir, project.EmptyDirectoryDigest)
	_ = os.Remove(emptyARIPath)
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, recClient, nil, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatalf("warm fast-path EnsureDestinationViaRBE failed: %v", err)
	}
	if fi, err := os.Stat(emptyARIPath); err != nil {
		t.Errorf("expected warm fast-path to recreate missing 0-byte empty ARI file %s, got err: %v", emptyARIPath, err)
	} else if fi.Mode().Perm() != 0444 {
		t.Errorf("empty ARI file mode = %04o, want 0444", fi.Mode().Perm())
	}

	// 4. isRBEBlobNotFoundError must recognize "gRPC status 5:" and "BatchReadBlobs response missing blob "
	// and oversize tree digests (> 32 MiB) in abfs-maps must be skipped without calling BatchReadBlobs.
	oversizeDigest := project.RBEDigest{
		Hash:      payloadDigest.Hash,
		SizeBytes: 64 * 1024 * 1024, // 64 MiB > 32 MiB limit
	}
	if err := project.RecordTreeDigestViaABFSMaps(ctx, mockEnv.client, inst.Name, inst.InstanceID, oversizeDigest); err != nil {
		t.Fatal(err)
	}
	for _, notFoundErr := range []error{
		fmt.Errorf("/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs failed with gRPC status 5: blob evicted"),
		fmt.Errorf("BatchReadBlobs response missing blob %s", payloadDigest),
	} {
		_ = os.RemoveAll(dest.AbsDir(wsRoot))
		nfClient := &orderRecordingRBEClient{
			RBEClient:    mockEnv.client,
			abfsCacheDir: freshCacheDir,
			batchReadErr: notFoundErr,
		}
		fetched := false
		_, misses, err := project.EnsureDestinationViaRBE(ctx, wsRoot, dest, nfClient, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
			fetched = true
			return os.WriteFile(filepath.Join(destDir, "tool"), payload, 0755)
		}, noopXattr, 5, 7*24*time.Hour)
		if err != nil {
			t.Fatalf("expected %q to be treated as RBE blob NOT_FOUND cache miss, got error: %v", notFoundErr, err)
		}
		if !fetched || misses != 1 {
			t.Errorf("expected cache miss fallback for %q, got fetched=%v misses=%d", notFoundErr, fetched, misses)
		}
	}

	// 5. Stale jiri-rbe-cipd-* temp directories in <abfsCacheDir>/tmp must be swept.
	staleTmpDir := filepath.Join(mockEnv.abfsCacheDir, "tmp", "jiri-rbe-cipd-stale999")
	if err := os.MkdirAll(filepath.Join(staleTmpDir, "ro"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(staleTmpDir, "ro"), 0555); err != nil {
		t.Fatal(err)
	}
	oldMtime := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(staleTmpDir, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}
	checkout := jiri.CheckoutFromContext(ctx)
	checkout.PrebuiltProvider = "rbe-casfs"
	checkout.RBEInstance = "projects/test-rbe/instances/default"
	checkout.RBEService = mockEnv.rbeServiceURL
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	provider, err := project.NewPrebuiltProvider(checkout, project.PrebuiltProviderOptions{
		RBEClient: mockEnv.client,
		SetXattr:  noopXattr,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.EnsureDestinations(ctx, wsRoot, []project.WorkspaceDestination{dest}, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleTmpDir); !os.IsNotExist(err) {
		t.Errorf("expected stale temp directory %s to be swept, got err=%v", staleTmpDir, err)
	}

	// 6. Preserved child destination must not have its permissions mutated or be overwritten when parent has a colliding path,
	// and composite destination where Package 1 has symlink/dir "collide" and Package 2 overwrites "collide" with a file must retain Package 2's file ARI.
	parentDest := project.WorkspaceDestination{
		RelPath: "prebuilt/parent_collide",
		Instances: []project.PackageCacheInstance{{
			Name:       "fuchsia/parent_collide",
			InstanceID: "iid-parent-collide-0000000000000000000001",
		}},
	}
	childDest := project.WorkspaceDestination{
		RelPath: "prebuilt/parent_collide/child",
		Instances: []project.PackageCacheInstance{{
			Name:       "fuchsia/child_collide",
			InstanceID: "iid-child-collide-00000000000000000000001",
		}},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, childDest, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		roDir := filepath.Join(destDir, "ro_inside_child")
		if err := os.MkdirAll(roDir, 0755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(roDir, "keep.txt"), []byte("keep"), 0644); err != nil {
			return err
		}
		return nil
	}, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	childRoDir := filepath.Join(wsRoot, "prebuilt", "parent_collide", "child", "ro_inside_child")
	if err := os.Chmod(childRoDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(childRoDir, 0755) })

	// Parent package contains a regular file named "child" that collides with the preserved nested child destination!
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, parentDest, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		return os.WriteFile(filepath.Join(destDir, "child"), []byte("parent-file-colliding-with-child-dir"), 0644)
	}, noopXattr, 5, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(childRoDir); err != nil {
		t.Fatalf("expected preserved child directory %s to survive parent colliding file materialization, got %v", childRoDir, err)
	} else if fi.Mode().Perm() != 0555 {
		t.Errorf("preserved child directory permissions were mutated: got %04o, want 0555", fi.Mode().Perm())
	}

	// Composite destination where Package 1 has directory "dir_to_file/old" and Package 2 replaces "dir_to_file" with a regular file.
	compDirToFile := project.WorkspaceDestination{
		RelPath: "prebuilt/comp_dir_to_file",
		Instances: []project.PackageCacheInstance{
			{Name: "fuchsia/c_dir", InstanceID: "iid-c-dir-0000000000000000000000000000001"},
			{Name: "fuchsia/c_file", InstanceID: "iid-c-file-000000000000000000000000000002"},
		},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, wsRoot, compDirToFile, mockEnv.client, func(_ context.Context, inst project.PackageCacheInstance, destDir string, _ uint) error {
		if strings.HasSuffix(inst.Name, "c_dir") {
			if err := os.MkdirAll(filepath.Join(destDir, "dir_to_file"), 0755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(destDir, "dir_to_file", "old"), []byte("old"), 0644)
		}
		return os.WriteFile(filepath.Join(destDir, "dir_to_file"), []byte("new-file"), 0644)
	}, noopXattr, 5, 7*24*time.Hour); err != nil {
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
}

func TestFetchPackages_SkipsFilterACLWhenAllDestinationsUpToDate(t *testing.T) {
	t.Parallel()

	ctx := xtest.NewContext(t)
	checkout := jiri.CheckoutFromContext(ctx)
	mockEnv := startMockRBECasfsEnv(t)
	checkout.PrebuiltProvider = "rbe-casfs"
	checkout.RBEInstance = "projects/test-rbe/instances/default"
	checkout.RBEService = mockEnv.rbeServiceURL
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	checkout.PrebuiltTTLRefresh = 7 * 24 * time.Hour
	checkout.PrebuiltJSON = "prebuilt.json"

	allowedInstID := "abcdef0123456789abcdef0123456789abcdef01"
	pkg := project.Package{
		Name:     "fuchsia_internal/vendor/allowed/linux-amd64",
		Version:  allowedInstID,
		Path:     "prebuilt/vendor/allowed",
		Internal: true,
	}
	pkgs := project.Packages{pkg.Key(): pkg}

	// Materialize the destination first via EnsureDestinationViaRBE so its .jiri_cache_hash stamp is fresh on disk.
	dest := project.WorkspaceDestination{
		RelPath: "prebuilt/vendor/allowed",
		Instances: []project.PackageCacheInstance{{
			Name:       pkg.Name,
			Version:    allowedInstID,
			InstanceID: allowedInstID,
		}},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, dest, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		return os.WriteFile(filepath.Join(destDir, "tool"), []byte("#!/bin/sh\n"), 0755)
	}, nil, 5, checkout.PrebuiltTTLRefresh); err != nil {
		t.Fatalf("EnsureDestinationViaRBE failed: %v", err)
	}

	// Install a mock cipd binary that fails and logs if invoked (e.g. by FilterACL / cipd acl-check).
	aclLogFile := filepath.Join(checkout.Root, "fetch_packages_acl.log")
	binDir := filepath.Join(checkout.RootMetaDir(), "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(checkout.CIPDPath())
	if err := os.WriteFile(checkout.CIPDPath(), []byte("#!/bin/sh\necho unexpected-cipd-call >> \""+aclLogFile+"\"\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. When hasInternalPkgs is true and .jiri_root/prebuilt.json does NOT exist yet,
	// FetchPackages must NOT take the fast-path (it must invoke FilterACL rather than assuming internal_access=true).
	checkout.RBEInstance = ""
	checkout.RBEService = ""
	checkout.ABFSCacheDir = t.TempDir()
	_ = project.FetchPackages(ctx, pkgs, 5)
	if _, err := os.Stat(aclLogFile); os.IsNotExist(err) {
		t.Fatalf("expected FetchPackages to run FilterACL when hasInternalPkgs is true and prebuilt.json is missing")
	}
	_ = os.Remove(aclLogFile)

	// 2. When hasInternalPkgs is true and .jiri_root/prebuilt.json has {"internal_access": false},
	// FetchPackages must ALSO NOT take the fast-path so a user who ran `cipd auth-login` re-runs FilterACL.
	prebuiltJSONPath := filepath.Join(checkout.RootMetaDir(), checkout.PrebuiltJSON)
	if err := os.WriteFile(prebuiltJSONPath, []byte("{\n    \"internal_access\": false\n}"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = project.FetchPackages(jiri.WithRunState(ctx), pkgs, 5)
	if _, err := os.Stat(aclLogFile); os.IsNotExist(err) {
		t.Fatalf("expected FetchPackages to run FilterACL when hasInternalPkgs is true and prebuilt.json has internal_access=false")
	}
	_ = os.Remove(aclLogFile)

	// 3. When hasInternalPkgs is true and .jiri_root/prebuilt.json has {"internal_access": true},
	// AND an obsolete nested child package exists inside the active parent package `prebuilt/vendor/allowed/obsolete_child`,
	// FetchPackages takes the warm fast-path, skips FilterACL, ensures empty ARI file, and garbage-collects
	// the nested obsolete child directory inside the active (read-only 0555) parent destination!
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
		t.Errorf("expected garbageCollectObsoletePrebuilt to remove nested obsolete child %s inside active parent destination, got err=%v", obsoleteChildDir, err)
	}
	if err := os.Chmod(filepath.Join(checkout.Root, "prebuilt", "vendor", "allowed"), 0755); err != nil {
		t.Fatal(err)
	}

	// Verify RunUnifiedPackageCachePipeline in rbe-casfs mode removes a legacy standalone <root>/.cipd directory.
	pubInstID := "1234567890abcdef1234567890abcdef12345678"
	pubPkg := project.Package{
		Name:     "fuchsia/tools/public/linux-amd64",
		Version:  pubInstID,
		Path:     "prebuilt/tools/public",
		Internal: false,
	}
	pubDest := project.WorkspaceDestination{
		RelPath: "prebuilt/tools/public",
		Instances: []project.PackageCacheInstance{{
			Name:       pubPkg.Name,
			Version:    pubInstID,
			InstanceID: pubInstID,
		}},
	}
	if _, _, err := project.EnsureDestinationViaRBE(ctx, checkout.Root, pubDest, mockEnv.client, func(_ context.Context, _ project.PackageCacheInstance, destDir string, _ uint) error {
		return os.WriteFile(filepath.Join(destDir, "pub-tool"), []byte("#!/bin/sh\n"), 0755)
	}, nil, 5, checkout.PrebuiltTTLRefresh); err != nil {
		t.Fatalf("EnsureDestinationViaRBE(pubDest) failed: %v", err)
	}
	legacyCipdDir := filepath.Join(checkout.Root, ".cipd")
	if err := os.MkdirAll(legacyCipdDir, 0755); err != nil {
		t.Fatal(err)
	}
	checkout.RBEInstance = "projects/test-rbe/instances/default"
	checkout.RBEService = mockEnv.rbeServiceURL
	checkout.ABFSCacheDir = mockEnv.abfsCacheDir
	if err := project.RunUnifiedPackageCachePipeline(ctx, project.Packages{pubPkg.Key(): pubPkg}, 5); err != nil {
		t.Fatalf("RunUnifiedPackageCachePipeline(rbe-casfs) failed: %v", err)
	}
	if _, err := os.Lstat(legacyCipdDir); !os.IsNotExist(err) {
		t.Errorf("expected RunUnifiedPackageCachePipeline(rbe-casfs) to remove legacy standalone .cipd dir, got err=%v", err)
	}

	// Verify that when PrebuiltProvider is default "cipd" (even if the destination is up-to-date in PackageCache),
	// FetchPackages does NOT take the rbe-casfs fast-path and instead runs the standard upstream FilterACL path.
	checkout.PrebuiltProvider = "cipd"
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
		t.Fatalf("expected standard cipd PrebuiltProvider to execute upstream FilterACL path (invoking cipd acl-check), but fast-path skipped it")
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

	// Ensure no ADC file is picked up from the host environment.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))

	// Stand up a mock GCE metadata server returning HTTP 200 to verify the
	// credential helper strictly takes precedence over GCE metadata.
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

	// Verify that when LUCI_AUTH_CREDENTIAL_HELPER is unset, GCE metadata continues to work seamlessly.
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

		// First two RPCs should reuse the cached token (helper executed once).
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

		// Phase 1: HTTP 401 must invalidate helper-tok-1, re-invoke helper, and retry with helper-tok-2.
		phase.Store(1)
		if _, err := client.FindMissingBlobs(context.Background(), []project.RBEDigest{sampleDigest}); err != nil {
			t.Fatalf("RPC after HTTP 401 retry failed: %v", err)
		}

		// Phase 2: gRPC status 16 must invalidate helper-tok-2, re-invoke helper, and retry with helper-tok-3.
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
			"Bearer helper-tok-1", // 401
			"Bearer helper-tok-2", // retry succeeds
			"Bearer helper-tok-2", // gRPC 16
			"Bearer helper-tok-3", // retry succeeds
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
		{
			name:       "non_zero_exit",
			helperBody: "echo 'helper exited badly' >&2\nexit 1\n",
		},
		{
			name:       "invalid_json",
			helperBody: "echo '{not-valid-json'\n",
		},
		{
			name:       "empty_token",
			helperBody: fmt.Sprintf("printf '{\"token\":\"\",\"expiry\":%q}\\n'\n", futureExpiry),
		},
		{
			name:       "expired_token",
			helperBody: fmt.Sprintf("printf '{\"token\":\"stale-tok\",\"expiry\":%q}\\n'\n", pastExpiry),
		},
		{
			name:       "invalid_expiry",
			helperBody: "echo '{\"token\":\"tok\",\"expiry\":\"not-a-timestamp\"}'\n",
		},
		{
			name:       "mismatched_auth_header",
			helperBody: fmt.Sprintf("printf '{\"token\":\"tok\",\"headers\":{\"Authorization\":\"Bearer other\"},\"expiry\":%q}\\n'\n", futureExpiry),
		},
		{
			name:       "missing_binary",
			missingBin: true,
		},
		{
			name:         "timeout",
			helperBody:   "exec sleep 10\n",
			shortTimeout: true,
		},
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

	t.Run("bytestream_read_resets_partial_buffer_on_retry", func(t *testing.T) {
		t.Parallel()

		largeData := bytes.Repeat([]byte("r"), 2*1024*1024+16)
		largeDigest := project.DigestBytes(largeData)
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			n := attempts.Add(1)
			w.Header().Set("Content-Type", "application/grpc+proto")
			w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
			if n == 1 {
				// Stream a partial chunk then terminate with gRPC status 14 in trailer.
				partial := project.MarshalByteStreamReadResponse(largeData[:1024])
				var outHdr [5]byte
				binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(partial)))
				_, _ = w.Write(outHdr[:])
				_, _ = w.Write(partial)
				w.Header().Set("Grpc-Status", "14")
				w.Header().Set("Grpc-Message", "The service is currently unavailable.")
				return
			}
			chunk := project.MarshalByteStreamReadResponse(largeData)
			var outHdr [5]byte
			binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(chunk)))
			_, _ = w.Write(outHdr[:])
			_, _ = w.Write(chunk)
			w.Header().Set("Grpc-Status", "0")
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
		got, err := client.BatchReadBlobs(context.Background(), []project.RBEDigest{largeDigest})
		if err != nil {
			t.Fatalf("BatchReadBlobs failed after gRPC 14 retry: %v", err)
		}
		if !bytes.Equal(got[largeDigest], largeData) {
			t.Errorf("BatchReadBlobs returned corrupted payload (len=%d, want %d)", len(got[largeDigest]), len(largeData))
		}
		if attempts.Load() != 2 {
			t.Errorf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("bytestream_write_retries_grpc_14", func(t *testing.T) {
		t.Parallel()

		largeData := bytes.Repeat([]byte("w"), 2*1024*1024+16)
		largeDigest := project.DigestBytes(largeData)
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			n := attempts.Add(1)
			w.Header().Set("Content-Type", "application/grpc+proto")
			if n == 1 {
				w.Header().Set("Grpc-Status", "14")
				w.Header().Set("Grpc-Message", "The service is currently unavailable.")
				return
			}
			w.Header().Set("Grpc-Status", "0")
			resp := project.MarshalByteStreamWriteResponse(largeDigest.SizeBytes)
			var outHdr [5]byte
			binary.BigEndian.PutUint32(outHdr[1:5], uint32(len(resp)))
			_, _ = w.Write(outHdr[:])
			_, _ = w.Write(resp)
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
		if err := client.BatchUpdateBlobs(context.Background(), map[project.RBEDigest][]byte{largeDigest: largeData}); err != nil {
			t.Fatalf("BatchUpdateBlobs failed after gRPC 14 retry: %v", err)
		}
		if attempts.Load() != 2 {
			t.Errorf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("context_cancellation_aborts_backoff", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			attempts.Add(1)
			// Cancel context shortly after first failure so backoff exits promptly.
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
