package main

// Programs often save by deleting a file and putting the new one in its place,
// and rclone does the same for a rename onto an existing name. A file with a
// public link therefore waits a moment before it is deleted: if its
// replacement shows up, the replacement takes over the link.

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/http"
	"path"
	"slices"
	"time"
)

// shortcut: a save slower than this loses the link; raise it if that happens.
const holdDelete = 15 * time.Second

type held struct {
	id    string
	timer *time.Timer
}

func clean(name string) string { return path.Clean("/" + name) }

// hold hides the file now and deletes it unless take comes first. A delete
// that fails is tried again: the program was told the file is gone. If the
// server refuses it, the file shows up again instead of staying there unseen.
func (c *client) hold(name, id string) {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()
	c.held[name] = &held{id, time.AfterFunc(c.holdFor, func() {
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if err := c.release(ctx, name); err != nil {
			var status *statusError
			if errors.As(err, &status) && status.code < 500 && status.code != http.StatusTooManyRequests {
				log.Printf("NOT deleted %s: %v", name, err)
				return
			}
			log.Printf("delete %s: %v, trying again", name, err)
			c.hold(name, id)
		}
	})}
}

// take claims a waiting file; the caller decides what happens to it.
func (c *client) take(name string) (string, bool) {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()
	h, ok := c.held[name]
	if !ok {
		return "", false
	}
	h.timer.Stop()
	delete(c.held, name)
	return h.id, true
}

// release deletes a waiting file at once.
func (c *client) release(ctx context.Context, name string) error {
	id, ok := c.take(name)
	if !ok {
		return nil
	}
	return c.change(ctx, c.cfg.Delete, vars{"id": id})
}

// flush deletes everything still waiting, before the program ends.
func (c *client) flush() {
	c.holdMu.Lock()
	names := slices.Collect(maps.Keys(c.held))
	c.holdMu.Unlock()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	for _, name := range names {
		if err := c.release(ctx, name); err != nil {
			log.Printf("NOT deleted %s: %v", name, err)
		}
	}
}

// visible picks the entries of a folder, without those waiting to be deleted.
func (c *client) visible(entries []entry, parent string) []entry {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()
	hidden := map[string]bool{}
	for _, h := range c.held {
		hidden[h.id] = true
	}
	var out []entry
	for _, e := range entries {
		if e.parent == parent && !hidden[e.id] {
			out = append(out, e)
		}
	}
	return out
}
