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

	"github.com/google/go-cmp/cmp"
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
				_, _ = io.Copy(io.Discard, c)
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
