// Copyright 2016 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package selfupdate

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"go.fuchsia.dev/jiri/gitutil"
	"go.fuchsia.dev/jiri/jiritest"
	"go.fuchsia.dev/jiri/jiritest/xtest"
)

func TestMain(m *testing.M) {
	jiritest.IsolateGitEnv()
	os.Exit(m.Run())
}

func TestGetCurrentCommit(t *testing.T) {
	t.Parallel()
	jirix := xtest.NewX(t)
	repoDir := t.TempDir()

	g := gitutil.New(jirix, gitutil.RootDirOpt(repoDir))
	if err := g.Init(repoDir); err != nil {
		t.Fatal(err)
	}
	if err := g.Config("user.email", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := g.Config("user.name", "Alice"); err != nil {
		t.Fatal(err)
	}
	if err := g.CommitWithMessage("initial commit"); err != nil {
		t.Fatal(err)
	}
	want, err := g.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	got, err := getCurrentCommit(jirix, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("wrong commit, want: %s, got: %s", want, got)
	}
}

func TestHasPrebuilt(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	_, err := downloadBinary(ts.URL, "abc123")
	if err != nil {
		t.Fatal(err)
	}
}

func TestDoesNotHavePrebuilt(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	_, err := downloadBinary(ts.URL, "abc123")
	if err != updateNotAvailableErr {
		t.Fatal(err)
	}
}

func TestDownloadBinary(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		b := bytes.NewBuffer([]byte("jiri"))
		b.WriteTo(w)
	}))
	defer ts.Close()

	b, err := downloadBinary(ts.URL, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if want, got := []byte("jiri"), b; !bytes.Equal(want, got) {
		t.Errorf("wrong file content, want: %s, got: %s\n", want, got)
	}
}

func TestUpdateExecutable(t *testing.T) {
	t.Parallel()
	content := []byte("old")

	f, err := os.CreateTemp(t.TempDir(), "jiri")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := updateExecutable(f.Name(), []byte("new")); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}

	if want, got := []byte("new"), b; !bytes.Equal(want, got) {
		t.Errorf("wrong file content, want: %s, got: %s\n", want, got)
	}
}
