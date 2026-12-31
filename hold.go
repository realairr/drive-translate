package main

// Programs often save by deleting a file and putting the new one in its place,
// and rclone does the same for a rename onto an existing name. A file with a
// link therefore waits a moment before it is deleted: if its replacement shows
// up, the replacement takes over the link.

import (
	"context"
	"log"
	"maps"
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

// hold hides the file now and deletes it unless take comes first.
func (c *client) hold(name, id string) {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()
	c.held[name] = &held{id, time.AfterFunc(c.holdFor, func() {
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if err := c.release(ctx, name); err != nil {
			log.Printf("delete %s: %v", name, err)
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
	_, err := c.change(ctx, "delete", entry{"id": id})
	return err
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
			log.Printf("delete %s: %v", name, err)
		}
	}
}

// hide returns the index without the files that wait to be deleted.
func (c *client) hide(s *state) *state {
	c.holdMu.Lock()
	defer c.holdMu.Unlock()
	out := *s
	out.Hidden = map[string]bool{}
	for _, h := range c.held {
		out.Hidden[h.id] = true
	}
	return &out
}
