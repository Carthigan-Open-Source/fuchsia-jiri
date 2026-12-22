// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package subcommands

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/subcommands"
	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/project"
)

func init() {
	project.SetAllowNonCasfsXattrFallbackForTest(true)
}

type mockRBECasfsIndexServer struct {
	rbeServiceURL string
	abfsCacheDir  string
	gcsEndpoint   string
	addIndexEntry func(pkgName, instID string, tree *project.RBETree)
}

func startMockRBECasfsServer(t *testing.T) *mockRBECasfsIndexServer {
	t.Helper()

	abfsDir, err := os.MkdirTemp("", "jiri-subcmd-cm-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abfsDir) })

	var mu sync.Mutex
	casStore := make(map[project.RBEDigest]bool)
	gcsObjects := make(map[string][]byte)

	httpSockPath := filepath.Join(abfsDir, "http.socket")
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
			CacheDir:    abfsDir,
		})
	})
	cmSrv := &http.Server{Handler: cmMux}
	go func() { _ = cmSrv.Serve(httpLn) }()
	t.Cleanup(func() { _ = cmSrv.Close() })

	readGRPCFrame := func(r io.Reader) ([]byte, error) {
		var hdr [5]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, err
		}
		length := binary.BigEndian.Uint32(hdr[1:5])
		msg := make([]byte, length)
		if _, err := io.ReadFull(r, msg); err != nil {
			return nil, err
		}
		return msg, nil
	}
	writeGRPCFrame := func(w io.Writer, msg []byte) {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[1:5], uint32(len(msg)))
		_, _ = w.Write(hdr[:])
		_, _ = w.Write(msg)
	}

	rbeMux := http.NewServeMux()
	rbeMux.HandleFunc("/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs", func(w http.ResponseWriter, r *http.Request) {
		frame, err := readGRPCFrame(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reqDigests, err := project.UnmarshalFindMissingBlobsRequest(frame)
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

	return &mockRBECasfsIndexServer{
		rbeServiceURL: rbeSrv.URL,
		abfsCacheDir:  abfsDir,
		gcsEndpoint:   gcsSrv.URL,
		addIndexEntry: func(pkgName, instID string, tree *project.RBETree) {
			mu.Lock()
			defer mu.Unlock()
			obj := "test-bucket/tbi/prebuilt/" + pkgName + "/" + instID + ".json"
			gcsObjects[obj] = tree.MarshalJSONBytes()
			for _, d := range tree.FileDigests() {
				casStore[d] = true
			}
		},
	}
}

func TestFetchPackages_LocalManifest_RBECasfs(t *testing.T) {
	srv := startMockRBECasfsServer(t)
	restoreEndpoint := project.SetPrebuiltTreeIndexEndpointForTest(srv.gcsEndpoint)
	t.Cleanup(restoreEndpoint)

	const indexURL = "gs://test-bucket/tbi/prebuilt"

	jqInstID := "0123456789abcdef0123456789abcdef01234567"
	jqPkgPath := "prebuilt/third_party/jq/linux-x64"
	jqBinPayload := "#!/bin/sh\necho jq-1.7\n"
	wantJQDigest := project.DigestBytes([]byte(jqBinPayload))

	shacInstID := "fedcba9876543210fedcba9876543210fedcba98"
	shacPkgPath := "prebuilt/third_party/shac/linux-x64"
	shacBinPayload := "#!/bin/sh\necho shac-0.1\n"
	wantShacDigest := project.DigestBytes([]byte(shacBinPayload))

	srv.addIndexEntry("fuchsia/third_party/jq/linux-amd64", jqInstID, &project.RBETree{
		RBEInstance: "projects/test-rbe/instances/default",
		Root: project.RBEDirectory{
			Directories: []project.RBEDirectory{{
				Name: "bin",
				Files: []project.RBEFileNode{{
					Name:         "jq",
					Digest:       wantJQDigest,
					IsExecutable: true,
				}},
			}},
		},
	})
	srv.addIndexEntry("fuchsia/third_party/shac/linux-amd64", shacInstID, &project.RBETree{
		Root: project.RBEDirectory{
			Files: []project.RBEFileNode{{
				Name:         "shac",
				Digest:       wantShacDigest,
				IsExecutable: true,
			}},
		},
	})

	setupWorkspace := func(t *testing.T, withIndex bool, manifestXML string, installMockCIPD bool) string {
		t.Helper()
		wsRoot := t.TempDir()

		var initArgs []string
		if withIndex {
			initArgs = append(
				initArgs,
				"-abfs-cache-dir="+srv.abfsCacheDir,
				"-prebuilt-tree-index="+indexURL,
			)
		}
		initArgs = append(initArgs, wsRoot)

		ic := &initCmd{}
		ifs := flag.NewFlagSet("init", flag.ContinueOnError)
		ic.SetFlags(ifs)
		if err := ifs.Parse(initArgs); err != nil {
			t.Fatalf("init Parse failed: %v", err)
		}
		if err := ic.run(context.Background(), ifs.Args()); err != nil {
			t.Fatalf("init run failed: %v", err)
		}

		if err := os.WriteFile(filepath.Join(wsRoot, jiri.JiriManifestFile), []byte(manifestXML), 0644); err != nil {
			t.Fatal(err)
		}

		if installMockCIPD {
			binDir := filepath.Join(wsRoot, jiri.RootMetaDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				t.Fatal(err)
			}
			// Mock cipd binary that unpacks requested instances into -root/instances/<id>
			// based on @Subdir lines in the master/subset ensure file.
			cipdScript := `#!/bin/sh
export PATH="/usr/bin:/bin:$PATH"
root=""
ef=""
while [ $# -gt 0 ]; do
  case "$1" in
    -root)
      shift
      root="$1"
      ;;
    -ensure-file)
      shift
      ef="$1"
      ;;
  esac
  shift
done
if [ -n "$root" ] && [ -n "$ef" ]; then
  subdir=""
  while IFS= read -r line; do
    case "$line" in
      "@Subdir "*)
        subdir="${line#@Subdir }"
        ;;
      "fuchsia/third_party/jq/"*)
        mkdir -p "$root/$subdir/bin"
        printf '%s' '` + jqBinPayload + `' > "$root/$subdir/bin/jq"
        chmod 0755 "$root/$subdir/bin/jq"
        ;;
      "fuchsia/third_party/shac/"*)
        mkdir -p "$root/$subdir"
        printf '%s' '` + shacBinPayload + `' > "$root/$subdir/shac"
        chmod 0755 "$root/$subdir/shac"
        ;;
      "fuchsia/third_party/unindexed/"*)
        mkdir -p "$root/$subdir/bin"
        printf '%s' '#!/bin/sh\necho unindexed\n' > "$root/$subdir/bin/tool"
        chmod 0755 "$root/$subdir/bin/tool"
        ;;
    esac
  done < "$ef"
fi
`
			if err := os.WriteFile(filepath.Join(binDir, "cipd"), []byte(cipdScript), 0755); err != nil {
				t.Fatal(err)
			}
		}
		return wsRoot
	}

	defaultManifest := `<manifest>
  <packages>
    <package name="fuchsia/third_party/jq/linux-amd64"
             version="` + jqInstID + `"
             path="` + jqPkgPath + `"/>
    <package name="fuchsia/third_party/shac/linux-amd64"
             version="` + shacInstID + `"
             path="` + shacPkgPath + `"/>
  </packages>
</manifest>
`

	runFetchPkgs := func(t *testing.T, wsRoot string, args []string) (subcommands.ExitStatus, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		env := &cmdline.Env{
			Stdout: &stdout,
			Stderr: &stderr,
			Vars:   map[string]string{},
		}
		ctx := cmdline.AddEnvToContext(context.Background(), env)
		cmd := &fetchPkgsCmd{
			cmdBase: cmdBase{
				topLevelFlags: jiri.TopLevelFlags{Root: wsRoot, Jobs: jiri.DefaultJobs, Color: "never"},
			},
		}
		fs := flag.NewFlagSet("fetch-packages", flag.ContinueOnError)
		cmd.SetFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("fs.Parse(%v) failed: %v", args, err)
		}
		status := cmd.Execute(ctx, fs)
		return status, stdout.String(), stderr.String()
	}

	// 1. Removed flags on fetch-packages must be rejected by flag parsing.
	for _, removedFlag := range []string{"-prebuilt-provider=rbe-casfs", "-rbe-local-cas-dir=/tmp/cas", "-rbe-instance=foo", "-rbe-service=bar", "-abfs-cache-dir=/tmp/abfs", "-prebuilt-ttl-refresh=24h"} {
		cmd := &fetchPkgsCmd{}
		fs := flag.NewFlagSet("fetch-packages", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		cmd.SetFlags(fs)
		if err := fs.Parse([]string{removedFlag}); err == nil {
			t.Errorf("expected fetch-packages FlagSet to reject removed flag %q, got nil", removedFlag)
		}
	}

	// 2. Indexed workspace (no mock CIPD binary, no <prebuilt_provider> tag, auto-discovered RBEInstance/RBERemote via /read-config):
	// materializes 0-byte virtual placeholder files with casfs.ari_size metadata and never creates .jiri_root/packages.
	ws1 := setupWorkspace(t, true, defaultManifest, false)
	status, _, stderr := runFetchPkgs(t, ws1, []string{
		"--local-manifest",
		"-skip-local-projects",
	})
	if status != subcommands.ExitSuccess {
		t.Fatalf("ws1 fetch-packages --local-manifest (prebuilt-tree-index) failed (status=%v): %s", status, stderr)
	}
	if _, err := os.Stat(filepath.Join(ws1, jiri.RootMetaDir, "packages")); !os.IsNotExist(err) {
		t.Errorf("expected ws1 .jiri_root/packages to never be created on index hits, got err=%v", err)
	}
	jqFi, err := os.Lstat(filepath.Join(ws1, jqPkgPath, "bin", "jq"))
	if err != nil {
		t.Fatalf("ws1 bin/jq missing: %v", err)
	}
	if jqFi.Size() != 0 {
		t.Errorf("ws1 bin/jq physical size = %d, want 0", jqFi.Size())
	}
	if jqFi.Mode()&0111 == 0 {
		t.Errorf("ws1 bin/jq mode = %o, want executable", jqFi.Mode())
	}
	stamp1, err := project.NewCacheStamp(filepath.Join(ws1, jqPkgPath)).ReadData()
	if err != nil {
		t.Fatalf("ws1 failed to read jq cache stamp: %v", err)
	}
	if !stamp1.Virtualized {
		t.Errorf("ws1 jq stamp Virtualized = false, want true")
	}
	wantJQARI := fmt.Sprintf("rbe:%s:%d:%d", wantJQDigest.Hash, wantJQDigest.SizeBytes, wantJQDigest.SizeBytes)
	if gotARI := stamp1.CasfsARIs[filepath.Join("bin", "jq")]; gotARI != wantJQARI {
		t.Errorf("ws1 jq stamp CasfsARIs[bin/jq] = %q, want %q", gotARI, wantJQARI)
	}

	// 3. Index miss falls back to plain physical CIPD materialization (Virtualized=false).
	unindexedID := "1111111111111111111111111111111111111111"
	mixedManifest := `<manifest>
  <packages>
    <package name="fuchsia/third_party/jq/linux-amd64"
             version="` + jqInstID + `"
             path="` + jqPkgPath + `"/>
    <package name="fuchsia/third_party/unindexed/linux-amd64"
             version="` + unindexedID + `"
             path="prebuilt/third_party/unindexed/linux-x64"/>
  </packages>
</manifest>
`
	wsMiss := setupWorkspace(t, true, mixedManifest, true)
	status, _, stderr = runFetchPkgs(t, wsMiss, []string{
		"--local-manifest",
		"-skip-local-projects",
	})
	if status != subcommands.ExitSuccess {
		t.Fatalf("wsMiss fetch-packages failed (status=%v): %s", status, stderr)
	}
	if fi, err := os.Lstat(filepath.Join(wsMiss, jqPkgPath, "bin", "jq")); err != nil || fi.Size() != 0 {
		t.Errorf("wsMiss indexed bin/jq = (%v, %v), want 0-byte virtual stub", fi, err)
	}
	unindexedTool := filepath.Join(wsMiss, "prebuilt/third_party/unindexed/linux-x64/bin/tool")
	if fi, err := os.Lstat(unindexedTool); err != nil || fi.Size() == 0 {
		t.Errorf("wsMiss unindexed bin/tool = (%v, %v), want non-empty physical file", fi, err)
	}
	missStamp, err := project.NewCacheStamp(filepath.Join(wsMiss, "prebuilt/third_party/unindexed/linux-x64")).ReadData()
	if err != nil {
		t.Fatalf("wsMiss failed to read unindexed stamp: %v", err)
	}
	if missStamp.Virtualized {
		t.Errorf("wsMiss unindexed stamp Virtualized = true, want false")
	}

	// 4. Legacy XML containing <prebuilt_provider>rbe-casfs</prebuilt_provider> WITHOUT
	// <prebuilt_tree_index> falls back cleanly to plain CIPD without erroring.
	wsLegacy := setupWorkspace(t, false, defaultManifest, true)
	legacyCfg := `<config>
  <prebuilt_provider>rbe-casfs</prebuilt_provider>
  <abfs_cache_dir>` + srv.abfsCacheDir + `</abfs_cache_dir>
</config>
`
	if err := os.WriteFile(filepath.Join(wsLegacy, jiri.RootMetaDir, jiri.ConfigFile), []byte(legacyCfg), 0644); err != nil {
		t.Fatal(err)
	}
	status, _, stderr = runFetchPkgs(t, wsLegacy, []string{
		"--local-manifest",
		"-skip-local-projects",
	})
	if status != subcommands.ExitSuccess {
		t.Fatalf("wsLegacy fetch-packages (legacy XML without prebuilt_tree_index) failed (status=%v): %s", status, stderr)
	}
	if fi, err := os.Lstat(filepath.Join(wsLegacy, jqPkgPath, "bin", "jq")); err != nil || fi.Size() == 0 {
		t.Errorf("wsLegacy bin/jq = (%v, %v), want physical CIPD file", fi, err)
	}

	// 5. Verify that fetch-packages with prebuilt_tree_index resolves transitive <import> manifests
	// via standard LocalProjects(FastScan) + LoadManifestFile (ignoring non-git directories
	// rather than reading uncommitted working-tree manifests for non-local-manifest imports).
	wsImport := setupWorkspace(t, true, defaultManifest, true)
	updateHistoryDir := filepath.Join(wsImport, jiri.RootMetaDir, "update_history")
	if err := os.MkdirAll(updateHistoryDir, 0755); err != nil {
		t.Fatal(err)
	}
	snapshotXML := `<manifest>
  <projects>
    <project name="snapshot-only-proj" path="subproj" remote="https://example.com/subproj" revision="0123456789abcdef0123456789abcdef01234567"/>
  </projects>
</manifest>
`
	if err := os.WriteFile(filepath.Join(updateHistoryDir, "latest"), []byte(snapshotXML), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsImport, "subproj"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsImport, "subproj", "manifest"), []byte(`<manifest/>`), 0644); err != nil {
		t.Fatal(err)
	}
	importManifestXML := `<manifest>
  <imports>
    <import name="snapshot-only-proj" manifest="manifest" remote="https://example.com/subproj"/>
  </imports>
</manifest>
`
	if err := os.WriteFile(filepath.Join(wsImport, jiri.JiriManifestFile), []byte(importManifestXML), 0644); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := runFetchPkgs(t, wsImport, []string{"--local-manifest"}); status == subcommands.ExitSuccess {
		t.Fatalf("expected prebuilt_tree_index fetch-packages --local-manifest to use standard LocalProjects(FastScan) + LoadManifestFile (requiring git JIRI_HEAD for non-local-manifest imports)")
	}
}
