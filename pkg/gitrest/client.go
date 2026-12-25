// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package gitrest is the write half of the API. It hands a fully rendered file
// to the vault's git-rest service, which commits and pushes it as the vault's
// own git identity. The API never touches git itself and the vault volume stays
// mounted read-only.
package gitrest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// HeaderGatewaySecret is the header git-rest reads the shared secret from.
const HeaderGatewaySecret = "X-Gateway-Secret"

// HeaderGatewayInitator is the caller-identity header git-rest's auth middleware
// requires to be non-empty — it answers 500 when the header is missing, before it
// ever checks the secret. The misspelling (missing the second "i") is deliberate
// and part of git-rest's frozen public contract, so it is reproduced verbatim.
const HeaderGatewayInitator = "X-Gateway-Initator"

// Initiator is the value this client sends in HeaderGatewayInitator. git-rest
// only checks that the header is non-empty; the value is what its request log
// records as the caller.
const Initiator = "vault-api"

// Client writes, deletes and lists vault files through git-rest.
type Client interface {
	// WriteFile replaces path with content. git-rest answers {"ok":true} and no
	// SHA, so the resulting commit is identified afterwards from git log, never
	// from this call's response.
	WriteFile(ctx context.Context, path string, content []byte) error
	// DeleteFile removes the vault-relative file at path. git-rest answers
	// {"ok":true} on success and 404 when the file is missing; a 404 surfaces as a
	// wrapped *StatusError so callers that treat "already gone" as success can.
	DeleteFile(ctx context.Context, path string) error
	// ListFiles returns the vault-relative paths matching glob. git-rest matches
	// glob with Go's filepath.Match against the full vault-relative path, so `*`
	// does not cross `/` and one `*` per path segment is required. A non-2xx answer
	// surfaces as a wrapped *StatusError.
	ListFiles(ctx context.Context, glob string) ([]string, error)
}

// StatusError is a non-2xx answer from git-rest. The handler maps it to the
// status the caller should see, so a refusal upstream is not reported as a
// failure of this API.
type StatusError struct {
	StatusCode int
	Body       string
}

// Error returns the git-rest status and the body it answered with.
func (e *StatusError) Error() string {
	return fmt.Sprintf("git-rest answered %d: %s", e.StatusCode, e.Body)
}

// Option configures a git-rest client.
type Option func(*clientOptions)

type clientOptions struct {
	health *Health
}

// WithHealth attaches a Health tracker to a client, so every git-rest
// round-trip it makes feeds the readiness write-stall signal.
func WithHealth(health *Health) Option {
	return func(options *clientOptions) {
		options.health = health
	}
}

// NewClient returns a Client that posts to baseURL. gatewaySecret is sent as
// X-Gateway-Secret; an empty secret sends no header, matching a git-rest
// instance started without one.
func NewClient(
	baseURL string,
	gatewaySecret string,
	httpClient *http.Client,
	options ...Option,
) Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	opts := clientOptions{}
	for _, option := range options {
		option(&opts)
	}
	return &client{
		baseURL:       strings.TrimSuffix(baseURL, "/"),
		gatewaySecret: gatewaySecret,
		httpClient:    httpClient,
		health:        opts.health,
		now:           time.Now,
	}
}

type client struct {
	baseURL       string
	gatewaySecret string
	httpClient    *http.Client
	health        *Health
	now           func() time.Time
}

// nowTime returns the client clock; tests constructing client directly fall
// back to time.Now.
func (c *client) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// send performs one git-rest HTTP call and logs one audit line per call
// (operation, method, path, status, duration, error). Every file and ref route
// goes through it.
func (c *client) send(
	ctx context.Context,
	request *http.Request,
	message string,
) (*http.Response, error) {
	started := c.nowTime()
	response, err := c.httpClient.Do(request)
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	glog.Infof(
		"git-rest %s: %s %s status=%d duration=%s err=%v",
		message,
		request.Method,
		request.URL.Path,
		status,
		c.nowTime().Sub(started),
		err,
	)
	if err != nil {
		return nil, errors.Wrap(ctx, err, message)
	}
	return response, nil
}

// WriteFile posts the complete file to git-rest.
func (c *client) WriteFile(ctx context.Context, path string, content []byte) (err error) {
	if c.health != nil {
		finish := c.health.Start("write file")
		defer func() { finish(err) }()
	}
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+"/api/v1/files/"+encodePath(path),
		bytes.NewReader(content),
	)
	if err != nil {
		return errors.Wrap(ctx, err, "build git-rest request")
	}
	request.Header.Set("Content-Type", "text/markdown; charset=utf-8")
	// git-rest refuses the request outright when this is missing, so it is set
	// unconditionally — it is caller identity, not a credential.
	request.Header.Set(HeaderGatewayInitator, Initiator)
	if c.gatewaySecret != "" {
		request.Header.Set(HeaderGatewaySecret, c.gatewaySecret)
	}

	response, err := c.send(ctx, request, "write file")
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return errors.Wrap(ctx, &StatusError{
			StatusCode: response.StatusCode,
			Body:       strings.TrimSpace(string(body)),
		}, "write file through git-rest")
	}
	// The body is {"ok":true}; it carries no SHA and nothing here depends on it.
	_, _ = io.Copy(io.Discard, response.Body)
	return nil
}

// DeleteFile removes the vault-relative file at path through git-rest.
func (c *client) DeleteFile(ctx context.Context, path string) error {
	request, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/files/"+encodePath(path), nil)
	if err != nil {
		return err
	}
	return c.doFile(ctx, request, nil, "delete file")
}

// ListFiles returns the vault-relative paths matching glob through git-rest.
// git-rest matches glob with Go's filepath.Match against the full vault-relative
// path, so `*` does not cross `/` and one `*` per path segment is required.
func (c *client) ListFiles(ctx context.Context, glob string) ([]string, error) {
	target := "/api/v1/files/?glob=" + url.QueryEscape(glob)
	request, err := c.newRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	var files []string
	if err := c.doFile(ctx, request, &files, "list files"); err != nil {
		return nil, err
	}
	return files, nil
}

// doFile sends a file route request and decodes a 2xx body into answer when
// answer is not nil. Unlike do it never maps 409 to ErrClaimConflict: delete and
// list have no compare-and-swap semantics, so every non-2xx is a *StatusError.
func (c *client) doFile(
	ctx context.Context,
	request *http.Request,
	answer interface{},
	message string,
) (err error) {
	if c.health != nil {
		finish := c.health.Start(message)
		defer func() { finish(err) }()
	}
	response, err := c.send(ctx, request, message)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return errors.Wrap(ctx, &StatusError{
			StatusCode: response.StatusCode,
			Body:       strings.TrimSpace(string(body)),
		}, message)
	}
	if answer == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil
	}
	if err := json.NewDecoder(response.Body).Decode(answer); err != nil {
		return errors.Wrap(ctx, err, message+": decode response")
	}
	return nil
}

// encodePath escapes each segment of a vault-relative path while keeping the
// separators, so git-rest sees the same directory structure it would read from
// disk.
func encodePath(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}
