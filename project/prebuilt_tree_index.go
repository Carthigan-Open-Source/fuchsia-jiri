// Copyright 2026 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package project

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// defaultGCSEndpoint is the GCS JSON API endpoint.
const defaultGCSEndpoint = "https://storage.googleapis.com"

var (
	prebuiltTreeIndexEndpointMu sync.Mutex
	prebuiltTreeIndexEndpoint   = defaultGCSEndpoint
)

// SetPrebuiltTreeIndexEndpointForTest overrides the default GCS JSON API
// endpoint used when NewPrebuiltTreeIndex is given an empty endpoint.
func SetPrebuiltTreeIndexEndpointForTest(endpoint string) (restore func()) {
	prebuiltTreeIndexEndpointMu.Lock()
	prev := prebuiltTreeIndexEndpoint
	if endpoint == "" {
		prebuiltTreeIndexEndpoint = defaultGCSEndpoint
	} else {
		prebuiltTreeIndexEndpoint = endpoint
	}
	prebuiltTreeIndexEndpointMu.Unlock()
	return func() {
		prebuiltTreeIndexEndpointMu.Lock()
		prebuiltTreeIndexEndpoint = prev
		prebuiltTreeIndexEndpointMu.Unlock()
	}
}

// PrebuiltTreeIndex resolves the tree of a CIPD package instance from the
// RBETree JSON that a trusted publisher wrote ahead of time to
// <prefix>/<package>/<instance_id>.json in a GCS bucket, after uploading the
// tree's blobs to RBE CAS.
type PrebuiltTreeIndex struct {
	bucket          string
	prefix          string
	endpoint        string
	httpClient      *http.Client
	tokenSource     func(ctx context.Context) (string, error)
	invalidateToken func(failedToken string)
	retryBaseDelay  time.Duration
}

type prebuiltIndexHTTPError struct {
	bucket     string
	obj        string
	statusCode int
	body       string
}

func (e *prebuiltIndexHTTPError) Error() string {
	return fmt.Sprintf("prebuilt tree index: GET gs://%s/%s: HTTP %d: %s", e.bucket, e.obj, e.statusCode, e.body)
}

func (e *prebuiltIndexHTTPError) httpStatusCode() int {
	return e.statusCode
}

// NewPrebuiltTreeIndex returns an index for indexURL ("gs://<bucket>/<prefix>").
// tokenSource supplies OAuth2 bearer tokens; a nil tokenSource or an empty
// token sends unauthenticated requests. An empty endpoint means the public GCS
// JSON API.
func NewPrebuiltTreeIndex(indexURL, endpoint string, httpClient *http.Client, tokenSource func(ctx context.Context) (string, error)) (*PrebuiltTreeIndex, error) {
	rest, ok := strings.CutPrefix(indexURL, "gs://")
	if !ok {
		return nil, fmt.Errorf("prebuilt tree index %q must be a gs://<bucket>/<prefix> URL", indexURL)
	}
	bucket, prefix, _ := strings.Cut(rest, "/")
	if bucket == "" {
		return nil, fmt.Errorf("prebuilt tree index %q has no bucket", indexURL)
	}
	if endpoint == "" {
		prebuiltTreeIndexEndpointMu.Lock()
		endpoint = prebuiltTreeIndexEndpoint
		prebuiltTreeIndexEndpointMu.Unlock()
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &PrebuiltTreeIndex{
		bucket:      bucket,
		prefix:      strings.Trim(prefix, "/"),
		endpoint:    strings.TrimRight(endpoint, "/"),
		httpClient:  httpClient,
		tokenSource: tokenSource,
	}, nil
}

func isValidIndexPackageName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return false
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// ObjectName returns the GCS object name holding inst's tree.
func (x *PrebuiltTreeIndex) ObjectName(inst PackageCacheInstance) string {
	return path.Join(x.prefix, inst.Name, inst.InstanceID+".json")
}

// Resolve fetches and validates inst's tree. It returns (nil, nil) if the index
// has no tree for inst. Transient 429/5xx responses are retried with exponential
// backoff, and 401 responses invalidate any cached token and retry once.
func (x *PrebuiltTreeIndex) Resolve(ctx context.Context, inst PackageCacheInstance) (*RBETree, error) {
	if !isValidIndexPackageName(inst.Name) || inst.InstanceID == "" || strings.Contains(inst.InstanceID, "/") || inst.InstanceID == "." || inst.InstanceID == ".." {
		return nil, fmt.Errorf("invalid package instance %q@%q", inst.Name, inst.InstanceID)
	}
	obj := x.ObjectName(inst)
	u := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media", x.endpoint, url.PathEscape(x.bucket), url.PathEscape(obj))
	var resolved *RBETree
	err := retryWithBackoff(ctx, x.retryBaseDelay, func() error {
		resolved = nil
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		var tok string
		if x.tokenSource != nil {
			tok, err = x.tokenSource(ctx)
			if err != nil {
				return fmt.Errorf("prebuilt tree index: %w", err)
			}
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
		}
		resp, err := x.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("prebuilt tree index: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusUnauthorized && x.invalidateToken != nil {
				x.invalidateToken(tok)
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return &prebuiltIndexHTTPError{
				bucket:     x.bucket,
				obj:        obj,
				statusCode: resp.StatusCode,
				body:       strings.TrimSpace(string(body)),
			}
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxRBETreeJSONBytes+1))
		if err != nil {
			return fmt.Errorf("prebuilt tree index: reading gs://%s/%s: %w", x.bucket, obj, err)
		}
		if len(data) > maxRBETreeJSONBytes {
			return fmt.Errorf("prebuilt tree index: gs://%s/%s exceeds %d bytes", x.bucket, obj, maxRBETreeJSONBytes)
		}
		tree, err := UnmarshalRBETree(data)
		if err != nil {
			return fmt.Errorf("prebuilt tree index: gs://%s/%s: %w", x.bucket, obj, err)
		}
		resolved = tree
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resolved, nil
}
