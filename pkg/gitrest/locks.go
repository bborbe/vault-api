// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitrest

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// LockRequest is the POST /api/v1/locks/{path} request body.
type LockRequest struct {
	LockCluster    string   `json:"lock_cluster"`
	LockJob        string   `json:"lock_job"`
	LockID         string   `json:"lock_id"`
	LockValidUntil string   `json:"lock_valid_until"`
	LockKeys       []string `json:"lock_keys"`
}

// LockResult is the POST /api/v1/locks/{path} 200 response body.
type LockResult struct {
	LockID         string `json:"lock_id"`
	LockValidUntil string `json:"lock_valid_until"`
	HeadSHA        string `json:"head_sha"`
}

// LockState is the GET /api/v1/locks/{path} 200 response body.
type LockState struct {
	LockID         string `json:"lock_id"`
	LockValidUntil string `json:"lock_valid_until"`
	HeadSHA        string `json:"head_sha"`
}

// LockReleaseResult is the DELETE /api/v1/locks/{path} 200 response body.
type LockReleaseResult struct {
	HeadSHA string `json:"head_sha"`
}

// ErrLockUpstream marks a transport failure, a timeout, a cancelled caller, or a
// 2xx answer that does not decode and validate as the lock contract shape. It is
// never wrapped by LockError; handlers map it to 503 LOCK_UPSTREAM_FAILED.
var ErrLockUpstream = stderrors.New("lock upstream failed")

// LockError is a non-2xx answer from git-rest's lock routes. Body is the raw
// response body bytes so the handler can relay a relayed status byte-for-byte.
type LockError struct {
	StatusCode int
	Body       []byte
}

// Error returns the git-rest status and the body it answered with.
func (e *LockError) Error() string {
	return fmt.Sprintf("git-rest answered %d: %s", e.StatusCode, e.Body)
}

// LockClient takes, reads and releases the lock inside one task file through
// git-rest's lock endpoints. It is separate from Client and RefClient because a
// lock call has a third outcome — a relayed refusal (409/422) whose body the
// caller must see — that a file write does not report.
type LockClient interface {
	// TakeLock posts the five lock fields to POST /api/v1/locks/{path}.
	TakeLock(ctx context.Context, path string, request LockRequest) (LockResult, error)
	// ReadLock performs git-rest's fresh remote read at GET /api/v1/locks/{path}.
	ReadLock(ctx context.Context, path string) (LockState, error)
	// ReleaseLock deletes the lock at DELETE /api/v1/locks/{path}?lock_id=<id>.
	ReleaseLock(ctx context.Context, path string, lockID string) (LockReleaseResult, error)
}

// NewLockClient returns a LockClient that talks to baseURL. ReadLock uses
// httpClient; TakeLock and ReleaseLock use a copy of it with Timeout set to
// lockTimeout. The gateway headers match NewClient: initiator always, secret only
// when non-empty. Options are honoured like NewClient's, but the caller that must
// not feed the write-stall tracker builds it with no WithHealth option.
func NewLockClient(
	baseURL string,
	gatewaySecret string,
	httpClient *http.Client,
	lockTimeout time.Duration,
	options ...Option,
) LockClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	derived := *httpClient
	derived.Timeout = lockTimeout
	opts := clientOptions{}
	for _, option := range options {
		option(&opts)
	}
	return &lockClient{
		baseURL:        strings.TrimSuffix(baseURL, "/"),
		gatewaySecret:  gatewaySecret,
		httpClient:     httpClient,
		lockHTTPClient: &derived,
		health:         opts.health,
	}
}

type lockClient struct {
	baseURL        string
	gatewaySecret  string
	httpClient     *http.Client
	lockHTTPClient *http.Client
	health         *Health
}

// TakeLock posts the five lock fields to git-rest's take route.
func (c *lockClient) TakeLock(
	ctx context.Context,
	path string,
	request LockRequest,
) (LockResult, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return LockResult{}, errors.Wrap(ctx, err, "marshal lock request")
	}
	httpRequest, err := c.newRequest(
		ctx,
		http.MethodPost,
		"/api/v1/locks/"+encodePath(path),
		body,
	)
	if err != nil {
		return LockResult{}, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")

	var result LockResult
	if err := c.do(ctx, c.lockHTTPClient, httpRequest, "TakeLock", &result, func() error {
		if result.HeadSHA == "" {
			return stderrors.New("response has no head_sha")
		}
		if result.LockID == "" {
			return stderrors.New("response has no lock_id")
		}
		return nil
	}); err != nil {
		return LockResult{}, err
	}
	return result, nil
}

// ReadLock performs git-rest's fresh remote read at the lock route.
func (c *lockClient) ReadLock(ctx context.Context, path string) (LockState, error) {
	httpRequest, err := c.newRequest(
		ctx,
		http.MethodGet,
		"/api/v1/locks/"+encodePath(path),
		nil,
	)
	if err != nil {
		return LockState{}, err
	}

	var state LockState
	if err := c.do(ctx, c.httpClient, httpRequest, "ReadLock", &state, func() error {
		if state.HeadSHA == "" {
			return stderrors.New("response has no head_sha")
		}
		if state.LockID == "" && state.LockValidUntil != "" {
			return stderrors.New("response has lock_valid_until without lock_id")
		}
		return nil
	}); err != nil {
		return LockState{}, err
	}
	return state, nil
}

// ReleaseLock deletes the lock at git-rest's release route.
func (c *lockClient) ReleaseLock(
	ctx context.Context,
	path string,
	lockID string,
) (LockReleaseResult, error) {
	httpRequest, err := c.newRequest(
		ctx,
		http.MethodDelete,
		"/api/v1/locks/"+encodePath(path)+"?lock_id="+url.QueryEscape(lockID),
		nil,
	)
	if err != nil {
		return LockReleaseResult{}, err
	}

	var result LockReleaseResult
	if err := c.do(ctx, c.lockHTTPClient, httpRequest, "ReleaseLock", &result, func() error {
		if result.HeadSHA == "" {
			return stderrors.New("response has no head_sha")
		}
		return nil
	}); err != nil {
		return LockReleaseResult{}, err
	}
	return result, nil
}

// newRequest builds a lock request carrying the headers git-rest requires.
func (c *lockClient) newRequest(
	ctx context.Context,
	method string,
	target string,
	body []byte,
) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+target, reader)
	if err != nil {
		glog.Warningf("lock request build failed: %v", err)
		return nil, errors.Wrapf(ctx, ErrLockUpstream, "build git-rest lock request: %v", err)
	}
	// git-rest answers 500 when this is missing, before it checks the secret, so
	// it is set unconditionally — it is caller identity, not a credential.
	request.Header.Set(HeaderGatewayInitator, Initiator)
	if c.gatewaySecret != "" {
		request.Header.Set(HeaderGatewaySecret, c.gatewaySecret)
	}
	return request, nil
}

// do sends one lock request and classifies the answer. A non-2xx answer is a
// *LockError carrying the exact status and raw body; every transport, decode or
// shape-validation failure wraps ErrLockUpstream.
func (c *lockClient) do(
	ctx context.Context,
	httpClient *http.Client,
	request *http.Request,
	call string,
	answer interface{},
	validate func() error,
) (err error) {
	if c.health != nil {
		finish := c.health.Start(call)
		defer func() { finish(err) }()
	}
	response, err := httpClient.Do(request)
	if err != nil {
		glog.Warningf("%s: git-rest lock call failed: %v", call, err)
		return errors.Wrapf(ctx, ErrLockUpstream, "%s: %v", call, err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		lockErr := &LockError{StatusCode: response.StatusCode, Body: body}
		glog.Warningf("%s: git-rest answered %d: %s", call, response.StatusCode, body)
		return errors.Wrap(ctx, lockErr, call+" through git-rest")
	}
	if err := json.NewDecoder(response.Body).Decode(answer); err != nil {
		glog.Warningf("%s: decode git-rest lock response: %v", call, err)
		return errors.Wrapf(ctx, ErrLockUpstream, "%s: decode response: %v", call, err)
	}
	if err := validate(); err != nil {
		glog.Warningf("%s: invalid git-rest lock response: %v", call, err)
		return errors.Wrapf(ctx, ErrLockUpstream, "%s: %v", call, err)
	}
	return nil
}
