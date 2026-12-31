package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// entry is one row of the server's index. The API sends every value as a string.
type entry map[string]string

func (e entry) size() int64 {
	n, _ := strconv.ParseInt(e["size"], 10, 64)
	return n
}

type state struct {
	User  entry   `json:"user"`
	Root  bool    `json:"root"` // the key also reaches the public directory
	Files []entry `json:"files"`

	Hidden map[string]bool `json:"-"` // IDs waiting to be deleted (hold.go)
}

// One answer may not hang the drive or fill the memory.
const (
	replyTimeout = 15 * time.Minute // a whole request with its JSON answer
	stateTimeout = 2 * time.Minute  // the index, which every operation waits for
	maxReply     = 256 << 20        // bytes of JSON
	maxWait      = time.Minute      // of Retry-After
)

type client struct {
	base, key string
	http      *http.Client
	timeout   time.Duration // replyTimeout; tests shorten it
	limit     int64         // maxReply; tests shrink it

	mu      sync.Mutex
	cached  *state
	fetched time.Time

	slots   chan struct{} // chunks in flight; the server takes 6 per user
	holdMu  sync.Mutex
	held    map[string]*held // by path
	holdFor time.Duration
}

func newClient(server, key string) *client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Counted from the end of the request, so slow chunks are not cut.
	transport.ResponseHeaderTimeout = 2 * time.Minute
	return &client{base: strings.TrimRight(server, "/") + "/", key: key, http: &http.Client{Transport: transport}, timeout: replyTimeout, limit: maxReply,
		slots: make(chan struct{}, 6), held: map[string]*held{}, holdFor: holdDelete}
}

// retryWait reads Retry-After, within one second and maxWait.
func retryWait(header string) time.Duration {
	seconds, err := strconv.Atoi(header)
	if err != nil || seconds < 1 {
		return time.Second
	}
	return time.Duration(min(seconds, int(maxWait/time.Second))) * time.Second
}

// do sends one request and waits out "Too many requests".
func (c *client) do(ctx context.Context, method, target string, body []byte, header http.Header) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.base+target, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for name, values := range header {
			req.Header[name] = values
		}
		req.Header.Set("Authorization", "Bearer "+c.key)
		res, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode != http.StatusTooManyRequests || attempt == 5 {
			if res.StatusCode >= 300 {
				defer res.Body.Close()
				text, _ := io.ReadAll(io.LimitReader(res.Body, 300))
				return nil, fmt.Errorf("api: %s: %s", res.Status, bytes.TrimSpace(text))
			}
			return res, nil
		}
		res.Body.Close()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retryWait(res.Header.Get("Retry-After"))):
		}
	}
}

func (c *client) post(ctx context.Context, target string, body []byte, out any) error {
	ctx, stop := context.WithTimeout(ctx, c.timeout)
	defer stop()
	res, err := c.do(ctx, http.MethodPost, target, body, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, c.limit)).Decode(out)
}

// change runs an operation that modifies the index.
func (c *client) change(ctx context.Context, op string, params entry) (entry, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	out := entry{}
	err = c.post(ctx, op, body, &out)
	c.forget()
	return out, err
}

// part sends one chunk of an upload. sum belongs to the last chunk only.
func (c *client) part(ctx context.Context, id string, offset int64, sum string, data []byte) error {
	query := url.Values{"id": {id}, "offset": {strconv.FormatInt(offset, 10)}}
	if sum != "" {
		query.Set("sha", sum)
		defer c.forget()
	}
	out := entry{}
	return c.post(ctx, "part?"+query.Encode(), data, &out)
}

// download opens a file from offset to its end.
func (c *client) download(ctx context.Context, id string, offset int64) (io.ReadCloser, error) {
	header := http.Header{}
	if offset > 0 {
		header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	res, err := c.do(ctx, http.MethodGet, "download?id="+url.QueryEscape(id), nil, header)
	if err != nil {
		return nil, err
	}
	if offset > 0 && res.StatusCode != http.StatusPartialContent {
		res.Body.Close()
		return nil, errors.New("api: server ignored the range")
	}
	return res.Body, nil
}

func (c *client) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = nil
}

// state returns the whole index, kept for a few seconds.
// shortcut: every change fetches it again; patch the cache in place if large
// accounts make copying many files slow.
func (c *client) state(ctx context.Context) (*state, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && time.Since(c.fetched) < 5*time.Second {
		return c.hide(c.cached), nil
	}
	out := &state{}
	ctx, stop := context.WithTimeout(ctx, stateTimeout)
	defer stop()
	if err := c.post(ctx, "state", []byte("{}"), out); err != nil {
		return nil, err
	}
	if out.User["login"] == "" {
		return nil, errors.New("api: the server did not accept the key")
	}
	c.cached, c.fetched = out, time.Now()
	return c.hide(out), nil
}
