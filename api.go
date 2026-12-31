package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// One answer may not hang the drive or fill the memory.
const (
	replyTimeout = 15 * time.Minute // a whole request with its JSON answer
	listTimeout  = 2 * time.Minute  // the listing, which every operation waits for
	maxReply     = 256 << 20        // bytes of JSON
	maxWait      = time.Minute      // of Retry-After
	listAge      = 5 * time.Second  // how long a listing is reused
)

// entry is one file or folder of the server.
type entry struct {
	id, name, parent string
	dir, shared      bool
	size             int64
	when             time.Time
}

type listing struct {
	entries     []entry
	used, total int64 // space, when the server tells
	fetched     time.Time
}

type client struct {
	cfg     *config
	http    *http.Client
	timeout time.Duration // replyTimeout; tests shorten it
	limit   int64         // maxReply; tests shrink it

	mu    sync.Mutex
	cache map[string]listing // by parent, or "" when the listing has everything

	slots   chan struct{} // chunks in flight
	holdMu  sync.Mutex
	held    map[string]*held // by path
	holdFor time.Duration
}

func newClient(cfg *config) *client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Counted from the end of the request, so slow uploads are not cut.
	transport.ResponseHeaderTimeout = 2 * time.Minute
	parallel := 1
	if cfg.Upload != nil {
		parallel = max(cfg.Upload.Parallel, 1)
	}
	// Go drops only Authorization and cookies here, a key may be in any header.
	redirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if first := via[0].URL; req.URL.Host != first.Host || req.URL.Scheme != first.Scheme {
			for name := range cfg.Headers {
				req.Header.Del(name)
			}
		}
		return nil
	}
	return &client{cfg: cfg, http: &http.Client{Transport: transport, CheckRedirect: redirect}, timeout: replyTimeout, limit: maxReply,
		cache: map[string]listing{}, slots: make(chan struct{}, parallel), held: map[string]*held{}, holdFor: holdDelete}
}

// retryWait reads Retry-After, within one second and maxWait.
func retryWait(header string) time.Duration {
	seconds, err := strconv.Atoi(header)
	if err != nil || seconds < 1 {
		return time.Second
	}
	return time.Duration(min(seconds, int(maxWait/time.Second))) * time.Second
}

func (c *client) request(ctx context.Context, method, target string, body io.Reader, header http.Header) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.URL, "/")+"/"+target, body)
	if err != nil {
		return nil, err
	}
	for name, value := range c.cfg.Headers {
		req.Header.Set(name, value)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	return req, nil
}

func (c *client) send(req *http.Request) (*http.Response, error) {
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		said, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return nil, &statusError{res.StatusCode, res.Header.Get("Retry-After"), fmt.Sprintf("api: %s: %s", res.Status, bytes.TrimSpace(said))}
	}
	return res, nil
}

type statusError struct {
	code        int
	after, text string
}

func (e *statusError) Error() string { return e.text }

// do sends one request and waits out "Too many requests".
func (c *client) do(ctx context.Context, method, target string, body []byte, header http.Header) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := c.request(ctx, method, target, reader, header)
		if err != nil {
			return nil, err
		}
		res, err := c.send(req)
		var status *statusError
		if !errors.As(err, &status) || status.code != http.StatusTooManyRequests || attempt == 5 {
			return res, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retryWait(status.after)):
		}
	}
}

// answer sends a request and decodes its JSON, if there is any.
func (c *client) answer(ctx context.Context, method, target string, body []byte, header http.Header) (any, error) {
	ctx, stop := context.WithTimeout(ctx, c.timeout)
	defer stop()
	res, err := c.do(ctx, method, target, body, header)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out any
	dec := json.NewDecoder(io.LimitReader(res.Body, c.limit))
	dec.UseNumber() // large IDs and sizes stay exact
	if err := dec.Decode(&out); err != nil && err != io.EOF {
		return nil, fmt.Errorf("api: unreadable answer: %w", err)
	}
	return out, nil
}

func (c *client) call(ctx context.Context, o op, v vars) (any, error) {
	method, target := v.target(o.Request)
	var body []byte
	header := http.Header{}
	if o.Body != nil {
		var err error
		if body, err = json.Marshal(v.fields(o.Body)); err != nil {
			return nil, err
		}
		header.Set("Content-Type", "application/json")
	}
	return c.answer(ctx, method, target, body, header)
}

// change runs an operation that modifies the server.
func (c *client) change(ctx context.Context, o *op, v vars) error {
	if o == nil || o.Request == "" {
		return os.ErrPermission
	}
	_, err := c.call(ctx, *o, v)
	c.forget()
	return err
}

func (c *client) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.cache)
}

// perFolder reports whether one listing holds a single folder.
func (o listOp) perFolder() bool {
	data, _ := json.Marshal(o.op)
	return bytes.Contains(data, []byte("{parent}"))
}

// list returns the entries of a folder, kept for a few seconds.
// shortcut: every change fetches it again; patch the cache in place if large
// accounts make copying many files slow.
func (c *client) list(ctx context.Context, parent string) (listing, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key, o := "", c.cfg.List
	if o.perFolder() {
		key = parent
	}
	got, ok := c.cache[key]
	if !ok || time.Since(got.fetched) >= listAge {
		ctx, stop := context.WithTimeout(ctx, listTimeout)
		defer stop()
		out, err := c.call(ctx, o.op, vars{"parent": parent})
		if err != nil {
			return listing{}, err
		}
		items, ok := lookup(out, o.Items).([]any)
		if !ok {
			return listing{}, fmt.Errorf("api: no list at %q in the answer, check url, key and list.items", o.Items)
		}
		got = listing{fetched: time.Now()}
		if o.Quota != "" {
			got.total, _ = strconv.ParseInt(text(lookup(out, o.Quota)), 10, 64)
		}
	items:
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if size := o.Fields["size"]; size != "" && !(o.Fields["dir"] != "" && matches(item, o.Fields["dir"])) {
				n, _ := strconv.ParseInt(text(lookup(item, size)), 10, 64)
				got.used += n // hidden entries such as trash take space too
			}
			for _, condition := range o.Skip {
				if matches(item, condition) {
					continue items
				}
			}
			field := func(name string) string {
				if o.Fields[name] == "" {
					return ""
				}
				return text(lookup(item, o.Fields[name]))
			}
			e := entry{id: field("id"), name: field("name"), parent: field("parent"),
				dir: o.Fields["dir"] != "" && matches(item, o.Fields["dir"]), shared: o.Link != "" && matches(item, o.Link)}
			if o.Fields["parent"] == "" {
				e.parent = parent
			}
			e.size, _ = strconv.ParseInt(field("size"), 10, 64)
			if seconds, err := strconv.ParseInt(field("modified"), 10, 64); err == nil {
				e.when = time.Unix(seconds, 0)
			} else {
				e.when, _ = time.Parse(time.RFC3339, field("modified"))
			}
			// A name with a slash in it would break out of its folder.
			if e.id != "" && e.name != "" && e.name != "." && e.name != ".." && !strings.ContainsAny(e.name, "/\\") {
				got.entries = append(got.entries, e)
			}
		}
		c.cache[key] = got
	}
	got.entries = c.visible(got.entries, parent)
	return got, nil
}

// download opens a file from offset to its end.
func (c *client) download(ctx context.Context, id string, offset int64) (io.ReadCloser, error) {
	header := http.Header{}
	if offset > 0 {
		header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	method, target := vars{"id": id}.target(c.cfg.Download.Request)
	res, err := c.do(ctx, method, target, nil, header)
	if err != nil {
		return nil, err
	}
	// A server without byte ranges sends everything; skip what was not asked.
	if offset > 0 && res.StatusCode != http.StatusPartialContent {
		if _, err := io.CopyN(io.Discard, res.Body, offset); err != nil {
			res.Body.Close()
			return nil, err
		}
	}
	return res.Body, nil
}
