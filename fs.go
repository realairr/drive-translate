package main

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/webdav"
)

type sizeKey struct{} // context value: Content-Length of the PUT being served

// node is a place in the tree the drive shows.
type node struct {
	entry
	fixed bool   // the top and the root folders: cannot be renamed or removed
	top   bool   // only holds other folders of "roots", nothing can be put into it
	under string // of a top folder: the start of the root names inside it
}

type drive struct{ api *client }

// children lists a folder.
func (d drive) children(ctx context.Context, dir node) ([]node, error) {
	var out []node
	if dir.top {
		added := map[string]bool{}
		for root, id := range d.api.cfg.Roots {
			rest, ok := strings.CutPrefix(root, dir.under)
			name, deeper, _ := strings.Cut(rest, "/")
			if !ok || added[name] {
				continue
			}
			added[name] = true
			n := node{entry: entry{name: name, dir: true}, fixed: true}
			if deeper == "" {
				n.id = id
			} else {
				n.top, n.under = true, dir.under+name+"/"
			}
			out = append(out, n)
		}
		slices.SortFunc(out, func(a, b node) int { return strings.Compare(a.name, b.name) })
		return out, nil
	}
	got, err := d.api.list(ctx, dir.id)
	if err != nil {
		return nil, err
	}
	mounted := map[string]bool{} // a folder named in "roots" shows only there
	for _, id := range d.api.cfg.Roots {
		mounted[id] = id != ""
	}
	seen := map[string]bool{}
	for _, e := range got.entries {
		// Two entries with one name: the drive shows the first.
		if !seen[e.name] && !mounted[e.id] {
			seen[e.name] = true
			out = append(out, node{entry: e})
		}
	}
	return out, nil
}

func (d drive) topNode() node {
	n := node{entry: entry{name: "/", dir: true}, fixed: true, top: true}
	if id, single := d.api.cfg.Roots[""]; single && len(d.api.cfg.Roots) == 1 {
		n.id, n.top = id, false
	}
	return n
}

func (d drive) find(ctx context.Context, name string) (node, error) {
	current := d.topNode()
	for _, part := range strings.Split(strings.Trim(clean(name), "/"), "/") {
		if part == "" {
			continue
		}
		inside, err := d.children(ctx, current)
		if err != nil {
			return node{}, err
		}
		i := slices.IndexFunc(inside, func(n node) bool { return n.name == part })
		if i < 0 {
			return node{}, os.ErrNotExist
		}
		current = inside[i]
	}
	return current, nil
}

// place resolves the folder a new name goes into.
func (d drive) place(ctx context.Context, name string) (node, string, error) {
	dir, base := path.Split(clean(name))
	parent, err := d.find(ctx, dir)
	if err != nil {
		return node{}, "", err
	}
	if !parent.dir || parent.top || base == "" {
		return node{}, "", os.ErrPermission
	}
	return parent, base, nil
}

// movable resolves an entry that may be renamed or removed.
func (d drive) movable(ctx context.Context, name string) (node, error) {
	n, err := d.find(ctx, name)
	if err == nil && n.fixed {
		err = os.ErrPermission
	}
	return n, err
}

func (d drive) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	// Existing comes first: rclone creates every parent and expects "exists".
	if _, err := d.find(ctx, name); err == nil {
		return os.ErrExist
	}
	parent, base, err := d.place(ctx, name)
	if err != nil {
		return err
	}
	if err := d.api.release(ctx, clean(name)); err != nil {
		return err
	}
	return d.api.change(ctx, d.api.cfg.Mkdir, vars{"name": base, "parent": parent.id})
}

func (d drive) RemoveAll(ctx context.Context, name string) error {
	n, err := d.movable(ctx, name)
	if err != nil {
		return err
	}
	if d.api.cfg.Delete == nil {
		return os.ErrPermission
	}
	if n.shared && !n.dir {
		// Another file of this name may be waiting already.
		if err := d.api.release(ctx, clean(name)); err != nil {
			return err
		}
		d.api.hold(clean(name), n.id)
		return nil
	}
	return d.api.change(ctx, d.api.cfg.Delete, vars{"id": n.id})
}

func (d drive) Rename(ctx context.Context, oldName, newName string) error {
	n, err := d.movable(ctx, oldName)
	if err != nil {
		return err
	}
	parent, base, err := d.place(ctx, newName)
	if err != nil {
		return err
	}
	to := clean(newName)
	if old, ok := d.api.take(to); ok {
		if !n.dir {
			// The content moves into the old file, which keeps its link.
			if err := d.transfer(ctx, n, parent, base, old); err != nil {
				d.api.hold(to, old)
				return err
			}
			return d.api.change(ctx, d.api.cfg.Delete, vars{"id": n.id})
		}
		if err := d.api.change(ctx, d.api.cfg.Delete, vars{"id": old}); err != nil {
			return err
		}
	}
	return d.api.change(ctx, d.api.cfg.Move, vars{"id": n.id, "parent": parent.id, "name": base})
}

// Copy lets the server copy if it can, else the content passes through here.
func (d drive) Copy(ctx context.Context, from, to string) error {
	n, err := d.find(ctx, from)
	if err != nil {
		return err
	}
	parent, base, err := d.place(ctx, to)
	if err != nil {
		return err
	}
	if n.fixed {
		return os.ErrPermission
	}
	if err := d.api.release(ctx, clean(to)); err != nil {
		return err
	}
	if d.api.cfg.Copy != nil {
		return d.api.change(ctx, d.api.cfg.Copy, vars{"id": n.id, "parent": parent.id, "name": base})
	}
	if n.dir {
		return os.ErrPermission
	}
	return d.transfer(ctx, n, parent, base, "")
}

// transfer uploads the content of n under a new name, replacing old if given.
func (d drive) transfer(ctx context.Context, n, parent node, name, old string) error {
	body, err := d.api.download(ctx, n.id, 0)
	if err != nil {
		return err
	}
	defer body.Close()
	w, err := d.upload(ctx, parent, name, n.size, old)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(w, body)
	if err := w.Close(); err != nil {
		return errors.Join(copyErr, err)
	}
	return nil
}

func (d drive) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	n, err := d.find(ctx, name)
	if err != nil {
		return nil, err
	}
	return info{n}, nil
}

func (d drive) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
		return d.create(ctx, name)
	}
	n, err := d.find(ctx, name)
	if err != nil {
		return nil, err
	}
	f := &reader{ctx: ctx, api: d.api, node: n}
	if n.dir {
		inside, err := d.children(ctx, n)
		if err != nil {
			return nil, err
		}
		for _, child := range inside {
			f.list = append(f.list, info{child})
		}
		if clean(name) == "/" {
			f.quota = d.quota(ctx)
		}
	}
	return f, nil
}

// create starts an upload. The size has to be known up front, and a transfer
// that stops early is aborted, so it never replaces a good file.
func (d drive) create(ctx context.Context, name string) (webdav.File, error) {
	size, ok := ctx.Value(sizeKey{}).(int64)
	if !ok || size < 0 {
		return nil, errors.New("upload without a length")
	}
	parent, base, err := d.place(ctx, name)
	if err != nil {
		return nil, err
	}
	at := clean(name)
	old, wasHeld := d.api.take(at) // deleted a moment ago: keep its link
	if !wasHeld {
		if n, err := d.find(ctx, name); err == nil {
			if n.dir {
				return nil, os.ErrPermission
			}
			old = n.id
		}
	}
	w, err := d.upload(ctx, parent, base, size, old)
	if wasHeld {
		if err != nil {
			d.api.hold(at, old)
		} else {
			w.onFail = func() { d.api.hold(at, old) }
		}
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

// quota reports used and free space, so the drive shows a real capacity bar.
func (d drive) quota(ctx context.Context) map[xml.Name]webdav.Property {
	if d.api.cfg.List.perFolder() {
		return nil // used space is unknown without the whole tree
	}
	got, err := d.api.list(ctx, "")
	if err != nil || got.total <= 0 {
		return nil
	}
	out := map[xml.Name]webdav.Property{}
	for name, value := range map[string]int64{"quota-used-bytes": got.used, "quota-available-bytes": max(got.total-got.used, 0)} {
		key := xml.Name{Space: "DAV:", Local: name}
		out[key] = webdav.Property{XMLName: key, InnerXML: []byte(strconv.FormatInt(value, 10))}
	}
	return out
}

// reader serves a download or a folder listing.
type reader struct {
	ctx    context.Context
	api    *client
	node   node
	offset int64
	body   io.ReadCloser
	list   []fs.FileInfo
	quota  map[xml.Name]webdav.Property
}

func (r *reader) Read(p []byte) (int, error) {
	if r.offset >= r.node.size {
		return 0, io.EOF
	}
	if r.body == nil {
		body, err := r.api.download(r.ctx, r.node.id, r.offset)
		if err != nil {
			return 0, err
		}
		r.body = body
	}
	n, err := r.body.Read(p)
	r.offset += int64(n)
	return n, err
}

func (r *reader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.offset
	case io.SeekEnd:
		offset += r.node.size
	}
	if offset < 0 {
		return 0, os.ErrInvalid
	}
	if offset != r.offset {
		r.Close()
		r.offset = offset
	}
	return offset, nil
}

func (r *reader) Close() error {
	if r.body == nil {
		return nil
	}
	err := r.body.Close()
	r.body = nil
	return err
}

func (r *reader) Readdir(int) ([]fs.FileInfo, error) { return r.list, nil }
func (r *reader) Stat() (os.FileInfo, error)         { return info{r.node}, nil }
func (r *reader) Write([]byte) (int, error)          { return 0, os.ErrPermission }

func (r *reader) DeadProps() (map[xml.Name]webdav.Property, error) { return r.quota, nil }
func (r *reader) Patch([]webdav.Proppatch) ([]webdav.Propstat, error) {
	return nil, os.ErrPermission
}

type info struct{ n node }

func (i info) Name() string       { return i.n.name }
func (i info) Size() int64        { return i.n.size }
func (i info) ModTime() time.Time { return i.n.when }
func (i info) IsDir() bool        { return i.n.dir }
func (i info) Sys() any           { return nil }
func (i info) Mode() os.FileMode {
	if i.n.dir {
		return os.ModeDir | 0700
	}
	return 0600
}

// ContentType keeps a listing from downloading files to guess their type.
func (i info) ContentType(context.Context) (string, error) {
	if t := mime.TypeByExtension(path.Ext(i.n.name)); t != "" {
		return t, nil
	}
	return "application/octet-stream", nil
}
