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

func startMockRBECasfsServer(t *testing.T) (rbeServiceURL string, abfsCacheDir string) {
	t.Helper()

	abfsDir, err := os.MkdirTemp("", "jiri-subcmd-cm-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(abfsDir) })

	var mu sync.Mutex
	localMaps := make(map[string][]string)
	casStore := make(map[project.RBEDigest][]byte)

	binSockPath := filepath.Join(abfsDir, "socket")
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
				_, _ = c.Write([]byte{0})
			}(conn)
		}
	}()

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
		frame, err := readGRPCFrame(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		blobs, err := project.UnmarshalBatchUpdateBlobsRequest(frame)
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
		frame, err := readGRPCFrame(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		digests, err := project.UnmarshalBatchReadBlobsRequest(frame)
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
	return rbeSrv.URL, abfsDir
}

func TestFetchPackages_LocalManifest_RBECasfs(t *testing.T) {
	t.Parallel()

	rbeServiceURL, abfsCacheDir := startMockRBECasfsServer(t)
	jqInstID := "0123456789abcdef0123456789abcdef01234567"
	jqPkgPath := "prebuilt/third_party/jq/linux-x64"
	jqBinPayload := "#!/bin/sh\necho jq-1.7\n"

	shacInstID := "fedcba9876543210fedcba9876543210fedcba98"
	shacPkgPath := "prebuilt/third_party/shac/linux-x64"
	shacBinPayload := "#!/bin/sh\necho shac-0.1\n"

	setupWorkspace := func(t *testing.T, provider string, explicitRBEFlags bool, installMockCIPD bool) string {
		t.Helper()
		wsRoot := t.TempDir()

		var initArgs []string
		if provider != "" {
			initArgs = append(
				initArgs,
				"-prebuilt-provider="+provider,
				"-prebuilt-ttl-refresh=168h",
				"-abfs-cache-dir="+abfsCacheDir,
			)
			if explicitRBEFlags {
				initArgs = append(
					initArgs,
					"-rbe-instance=projects/test-rbe/instances/default",
					"-rbe-service="+rbeServiceURL,
				)
			}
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

		manifestXML := `<manifest>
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
		if err := os.WriteFile(filepath.Join(wsRoot, jiri.JiriManifestFile), []byte(manifestXML), 0644); err != nil {
			t.Fatal(err)
		}

		if installMockCIPD {
			binDir := filepath.Join(wsRoot, jiri.RootMetaDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				t.Fatal(err)
			}
			// Mock cipd binary that inspects -ensure-file and unpacks the requested package into -root.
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
  if grep -q "fuchsia/third_party/jq" "$ef"; then
    mkdir -p "$root/bin"
    printf '%s' '` + jqBinPayload + `' > "$root/bin/jq"
    chmod 0755 "$root/bin/jq"
  fi
  if grep -q "fuchsia/third_party/shac" "$ef"; then
    mkdir -p "$root"
    printf '%s' '` + shacBinPayload + `' > "$root/shac"
    chmod 0755 "$root/shac"
  fi
fi
`
			if err := os.WriteFile(filepath.Join(binDir, "cipd"), []byte(cipdScript), 0755); err != nil {
				t.Fatal(err)
			}
		}
		return wsRoot
	}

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

	// 1. Removed duplicate flags on fetch-packages must be rejected by flag parsing.
	for _, removedFlag := range []string{"-prebuilt-provider=rbe-casfs", "-rbe-local-cas-dir=/tmp/cas", "-rbe-instance=foo", "-rbe-service=bar", "-abfs-cache-dir=/tmp/abfs", "-prebuilt-ttl-refresh=24h"} {
		cmd := &fetchPkgsCmd{}
		fs := flag.NewFlagSet("fetch-packages", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		cmd.SetFlags(fs)
		if err := fs.Parse([]string{removedFlag}); err == nil {
			t.Errorf("expected fetch-packages FlagSet to reject removed flag %q, got nil", removedFlag)
		}
	}

	// 2. Workspace 1 (Cold RBE, prebuilt-provider=rbe-casfs, auto-discovered RBEInstance/RBERemote via /read-config):
	// unpacks via ephemeral temp dir, populates abfs-maps + RBE CAS, virtualizes 0-byte files, and never creates .jiri_root/packages.
	ws1 := setupWorkspace(t, "rbe-casfs", false, true)
	status, _, stderr := runFetchPkgs(t, ws1, []string{
		"--local-manifest",
		"-skip-local-projects",
	})
	if status != subcommands.ExitSuccess {
		t.Fatalf("ws1 fetch-packages --local-manifest (rbe-casfs) failed (status=%v): %s", status, stderr)
	}
	if _, err := os.Stat(filepath.Join(ws1, jiri.RootMetaDir, "packages")); !os.IsNotExist(err) {
		t.Errorf("expected ws1 .jiri_root/packages to never be created by rbe-casfs, got err=%v", err)
	}

	// 3. Workspace 2 (Warm RBE, no mock CIPD binary and no .jiri_root/packages, prebuilt-provider=rbe-casfs):
	// materializes 0-byte virtual placeholder files with casfs.ari_size metadata.
	ws2 := setupWorkspace(t, "rbe-casfs", false, false)
	status, _, stderr = runFetchPkgs(t, ws2, []string{
		"--local-manifest",
		"-skip-local-projects",
	})
	if status != subcommands.ExitSuccess {
		t.Fatalf("ws2 fetch-packages --local-manifest (rbe-casfs) failed (status=%v): %s", status, stderr)
	}
	if _, err := os.Stat(filepath.Join(ws2, jiri.RootMetaDir, "packages")); !os.IsNotExist(err) {
		t.Errorf("expected ws2 .jiri_root/packages to never be created by rbe-casfs, got err=%v", err)
	}
	jqFi2, err := os.Lstat(filepath.Join(ws2, jqPkgPath, "bin", "jq"))
	if err != nil {
		t.Fatalf("ws2 bin/jq missing: %v", err)
	}
	if jqFi2.Size() != 0 {
		t.Errorf("ws2 (rbe-casfs) bin/jq physical size = %d, want 0", jqFi2.Size())
	}
	if jqFi2.Mode()&0111 == 0 {
		t.Errorf("ws2 (rbe-casfs) bin/jq mode = %o, want executable", jqFi2.Mode())
	}

	stamp2, err := project.NewCacheStamp(filepath.Join(ws2, jqPkgPath)).ReadData()
	if err != nil {
		t.Fatalf("ws2 failed to read jq cache stamp: %v", err)
	}
	if !stamp2.Virtualized {
		t.Errorf("ws2 jq stamp Virtualized = false, want true")
	}
	wantJQDigest := project.DigestBytes([]byte(jqBinPayload))
	wantJQARI := fmt.Sprintf("rbe:%s:%d:%d", wantJQDigest.Hash, wantJQDigest.SizeBytes, wantJQDigest.SizeBytes)
	if gotARI := stamp2.CasfsARIs[filepath.Join("bin", "jq")]; gotARI != wantJQARI {
		t.Errorf("ws2 jq stamp CasfsARIs[bin/jq] = %q, want %q", gotARI, wantJQARI)
	}

	// 4. Workspace 3: Explicit -rbe-instance and -rbe-service overrides on jiri init also succeed.
	ws3 := setupWorkspace(t, "rbe-casfs", true, false)
	status, _, stderr = runFetchPkgs(t, ws3, []string{
		"--local-manifest",
		"-skip-local-projects",
	})
	if status != subcommands.ExitSuccess {
		t.Fatalf("ws3 fetch-packages --local-manifest (explicit -rbe-instance/-rbe-service) failed (status=%v): %s", status, stderr)
	}

	// 5. Verify that fetch-packages in rbe-casfs mode resolves transitive <import> manifests
	// via standard LocalProjects(FastScan) + LoadManifestFile (ignoring non-git directories
	// rather than reading uncommitted working-tree manifests for non-local-manifest imports).
	wsImport := setupWorkspace(t, "rbe-casfs", false, true)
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
		t.Fatalf("expected rbe-casfs fetch-packages --local-manifest to use standard LocalProjects(FastScan) + LoadManifestFile (requiring git JIRI_HEAD for non-local-manifest imports)")
	}
}
