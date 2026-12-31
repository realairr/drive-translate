package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"hash"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"
)

// publicRoot is the parent ID of top-level entries in the public directory.
const publicRoot = "listed"

// Sent one after another; the server takes up to 90 MB per chunk.
const chunkSize = 8 << 20

type sizeKey struct{} // context value: Content-Length of the PUT being served

// node is a place in the tree the drive shows.
type node struct {
	name   string
	dir    bool
	shared bool   // has a public or token link
	fixed  bool   // part of the layout: cannot be renamed, removed or written into
	id     string // entry ID; for a folder the parent ID of its children
	owner  string
	size   int64
	when   time.Time
}

func entryNode(e entry) node {
	touched, _ := strconv.ParseInt(e["touched"], 10, 64)
	return node{name: e["name"], dir: e["kind"] == "folder", shared: e["access"] == "public" || e["access"] == "token", id: e["id"], owner: e["owner"], size: e.size(), when: time.Unix(touched, 0)}
}

// backups returns root's own top-level "backups" folder, shown beside public.
func backups(s *state) (entry, bool) {
	for _, e := range s.Files {
		if e["kind"] == "folder" && e["trash"] == "0" && e["owner"] == s.User["login"] && e["parent"] == "" && strings.EqualFold(e["name"], "backups") {
			return e, true
		}
	}
	return nil, false
}

// children lists a folder. A root key shows the same tree as the web panel:
// /public, /users/<login> and /backups. Other keys show their own files.
func children(s *state, dir node) []node {
	login := s.User["login"]
	if s.Root && dir.fixed {
		switch dir.id {
		case "top":
			out := []node{
				{name: "public", dir: true, id: publicRoot},
				{name: "users", dir: true, fixed: true, id: "users"},
			}
			if b, ok := backups(s); ok {
				n := entryNode(b)
				n.name = "backups"
				out = append(out, n)
			}
			return out
		case "users":
			return []node{{name: login, dir: true, id: "", owner: login}}
		}
	}
	parent, owner := dir.id, dir.owner
	if parent == "top" {
		parent, owner = "", login
	}
	if parent == publicRoot {
		owner = ""
	}
	skip := ""
	if b, ok := backups(s); ok && s.Root && parent == "" {
		skip = b["id"]
	}
	var out []node
	seen := map[string]bool{}
	for _, e := range s.Files {
		// The same name may sit on two disks; the drive shows the first one.
		if e["parent"] != parent || e["owner"] != owner || e["trash"] != "0" || e["kind"] == "upload" || e["id"] == skip || s.Hidden[e["id"]] || seen[e["name"]] {
			continue
		}
		seen[e["name"]] = true
		out = append(out, entryNode(e))
	}
	return out
}

func topNode(s *state) node {
	n := node{name: "/", dir: true, fixed: s.Root, id: "top"}
	if !s.Root {
		n.owner = s.User["login"]
	}
	return n
}

func find(s *state, name string) (node, error) {
	current := topNode(s)
	for _, part := range strings.Split(strings.Trim(path.Clean("/"+name), "/"), "/") {
		if part == "" {
			continue
		}
		found := false
		for _, child := range children(s, current) {
			if child.name == part {
				current, found = child, true
				break
			}
		}
		if !found {
			return node{}, os.ErrNotExist
		}
	}
	return current, nil
}

// parentID is what the API expects for something placed in dir.
func parentID(dir node) string {
	if dir.id == "top" {
		return ""
	}
	return dir.id
}

type drive struct{ api *client }

// place resolves the folder a new name goes into.
func (d drive) place(ctx context.Context, name string) (*state, node, string, error) {
	s, err := d.api.state(ctx)
	if err != nil {
		return nil, node{}, "", err
	}
	dir, base := path.Split(path.Clean("/" + name))
	parent, err := find(s, dir)
	if err != nil {
		return nil, node{}, "", err
	}
	if !parent.dir || parent.fixed || base == "" {
		return nil, node{}, "", os.ErrPermission
	}
	return s, parent, base, nil
}

// movable resolves an entry that may be renamed or removed.
func (d drive) movable(ctx context.Context, name string) (node, error) {
	s, err := d.api.state(ctx)
	if err != nil {
		return node{}, err
	}
	n, err := find(s, name)
	if err != nil {
		return node{}, err
	}
	// Top-level folders of the layout (public, users/<login>, backups) stay.
	depth := strings.Count(path.Clean("/"+name), "/")
	layout := s.Root && (depth == 1 || depth == 2 && strings.HasPrefix(path.Clean("/"+name), "/users/"))
	if n.fixed || n.id == "" || n.id == "top" || layout {
		return node{}, os.ErrPermission
	}
	return n, nil
}

func (d drive) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	// Existing comes first: rclone creates every parent and expects "exists".
	if _, err := d.Stat(ctx, name); err == nil {
		return os.ErrExist
	}
	_, parent, base, err := d.place(ctx, name)
	if err != nil {
		return err
	}
	if err := d.api.release(ctx, clean(name)); err != nil {
		return err
	}
	_, err = d.api.change(ctx, "folder", entry{"name": base, "parent": parentID(parent)})
	return err
}

// RemoveAll moves the entry to the server's trash.
func (d drive) RemoveAll(ctx context.Context, name string) error {
	n, err := d.movable(ctx, name)
	if err != nil {
		return err
	}
	if n.shared && !n.dir {
		d.api.hold(clean(name), n.id)
		return nil
	}
	_, err = d.api.change(ctx, "delete", entry{"id": n.id})
	return err
}

func (d drive) Rename(ctx context.Context, oldName, newName string) error {
	n, err := d.movable(ctx, oldName)
	if err != nil {
		return err
	}
	_, parent, base, err := d.place(ctx, newName)
	if err != nil {
		return err
	}
	if old, ok := d.api.take(clean(newName)); ok {
		if !n.dir {
			return d.overwrite(ctx, n, parent, base, old)
		}
		if _, err := d.api.change(ctx, "delete", entry{"id": old}); err != nil {
			return err
		}
	}
	_, err = d.api.change(ctx, "move", entry{"id": n.id, "parent": parentID(parent), "name": base})
	return err
}

// copyable reports whether name is an entry the server can copy.
func (d drive) copyable(ctx context.Context, name string) error {
	s, err := d.api.state(ctx)
	if err != nil {
		return err
	}
	n, err := find(s, name)
	if err != nil {
		return err
	}
	if n.fixed || n.id == "" || n.id == "top" || n.id == publicRoot {
		return os.ErrPermission
	}
	return nil
}

// Copy lets the server copy, so nothing travels through this machine.
func (d drive) Copy(ctx context.Context, from, to string) error {
	s, err := d.api.state(ctx)
	if err != nil {
		return err
	}
	n, err := find(s, from)
	if err != nil {
		return err
	}
	_, parent, base, err := d.place(ctx, to)
	if err != nil {
		return err
	}
	if n.fixed {
		return os.ErrPermission
	}
	if err := d.api.release(ctx, clean(to)); err != nil {
		return err
	}
	_, err = d.api.change(ctx, "copy", entry{"id": n.id, "parent": parentID(parent), "name": base})
	return err
}

func (d drive) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	s, err := d.api.state(ctx)
	if err != nil {
		return nil, err
	}
	n, err := find(s, name)
	if err != nil {
		return nil, err
	}
	return info{n}, nil
}

func (d drive) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
		return d.create(ctx, name)
	}
	s, err := d.api.state(ctx)
	if err != nil {
		return nil, err
	}
	n, err := find(s, name)
	if err != nil {
		return nil, err
	}
	f := &reader{ctx: ctx, api: d.api, node: n}
	if n.dir {
		for _, child := range children(s, n) {
			f.list = append(f.list, info{child})
		}
		if n.id == "top" {
			f.quota = quota(s)
		}
	}
	return f, nil
}

// create starts an upload. The size has to be known up front, and nothing
// becomes a file before that many bytes arrived, so a broken transfer can
// never replace a good file with a shorter one.
func (d drive) create(ctx context.Context, name string) (webdav.File, error) {
	size, ok := ctx.Value(sizeKey{}).(int64)
	if !ok || size < 0 {
		return nil, errors.New("upload without a length")
	}
	s, parent, base, err := d.place(ctx, name)
	if err != nil {
		return nil, err
	}
	params := entry{"name": base, "parent": parentID(parent), "size": strconv.FormatInt(size, 10)}
	if old, ok := d.api.take(clean(name)); ok {
		params["replaces"] = old // deleted a moment ago: keep its link
	} else if old, err := find(s, name); err == nil {
		if old.dir {
			return nil, os.ErrPermission
		}
		params["replaces"] = old.id
	}
	return d.upload(ctx, params, base, size)
}

func (d drive) upload(ctx context.Context, params entry, name string, size int64) (*writer, error) {
	out, err := d.api.change(ctx, "upload", params)
	if err != nil {
		return nil, err
	}
	return &writer{ctx: ctx, api: d.api, id: out["id"], name: name, size: size, sum: sha256.New()}, nil
}

// overwrite gives the file old the content of n, so old's link survives a save
// through a temporary file. n is removed only once the new version is complete.
func (d drive) overwrite(ctx context.Context, n, parent node, name, old string) error {
	body, err := d.api.download(ctx, n.id, 0)
	if err != nil {
		return err
	}
	defer body.Close()
	w, err := d.upload(ctx, entry{"name": name, "parent": parentID(parent), "size": strconv.FormatInt(n.size, 10), "replaces": old}, name, n.size)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(w, body)
	if err := w.Close(); err != nil {
		return errors.Join(copyErr, err)
	}
	_, err = d.api.change(ctx, "delete", entry{"id": n.id})
	return err
}

type writer struct {
	ctx        context.Context
	api        *client
	id, name   string
	size, sent int64 // sent: bytes handed to a chunk
	buf        []byte
	sum        hash.Hash
	last       bool          // the final chunk was handed over
	prev       chan struct{} // closed when the chunk before is through
	wg         sync.WaitGroup

	mu  sync.Mutex
	err error // the first failure
}

func (w *writer) failed() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

func (w *writer) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = err
	}
}

func (w *writer) Write(p []byte) (int, error) {
	if err := w.failed(); err != nil {
		return 0, err
	}
	written := len(p)
	for len(p) > 0 {
		want := int(min(chunkSize, w.size-w.sent)) - len(w.buf)
		if want <= 0 {
			w.fail(errors.New("more data than announced"))
			return 0, w.failed()
		}
		take := min(want, len(p))
		w.buf = append(w.buf, p[:take]...)
		w.sum.Write(p[:take])
		p = p[take:]
		if take == want {
			w.send()
		}
	}
	return written, w.failed()
}

// send hands the buffered chunk to a goroutine; it blocks while all slots are
// busy. The server writes chunks in order and lets early ones wait.
func (w *writer) send() {
	data, offset := w.buf, w.sent
	w.buf, w.sent = nil, offset+int64(len(data))
	sum := ""
	if w.sent == w.size {
		sum, w.last = hex.EncodeToString(w.sum.Sum(nil)), true
	}
	select {
	case w.api.slots <- struct{}{}:
	case <-w.ctx.Done():
		w.fail(w.ctx.Err())
		return
	}
	before, mine := w.prev, make(chan struct{})
	w.prev = mine
	w.wg.Add(1)
	go func() {
		defer func() {
			<-w.api.slots
			close(mine)
			w.wg.Done()
		}()
		err := w.api.part(w.ctx, w.id, offset, sum, data)
		if err != nil && before != nil {
			// The server may have given up waiting for the chunk before.
			<-before
			if w.failed() == nil {
				err = w.api.part(w.ctx, w.id, offset, sum, data)
			}
		}
		if err != nil {
			w.fail(err)
		}
	}()
}

func (w *writer) Close() error {
	if w.size == 0 && !w.last {
		w.send()
	}
	w.wg.Wait()
	err := w.failed()
	if err == nil && w.last {
		return nil
	}
	// The request may be gone already; the cancel still has to reach the server.
	ctx, stop := context.WithTimeout(context.WithoutCancel(w.ctx), 30*time.Second)
	defer stop()
	w.api.change(ctx, "cancel", entry{"id": w.id})
	if err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (w *writer) Stat() (os.FileInfo, error) {
	return info{node{name: w.name, id: w.id, size: w.size, when: time.Now()}}, nil
}
func (w *writer) Read([]byte) (int, error)           { return 0, os.ErrPermission }
func (w *writer) Seek(int64, int) (int64, error)     { return 0, os.ErrPermission }
func (w *writer) Readdir(int) ([]fs.FileInfo, error) { return nil, os.ErrPermission }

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

// quota reports used and free space, so the drive shows a real capacity bar.
func quota(s *state) map[xml.Name]webdav.Property {
	total, _ := strconv.ParseInt(s.User["quota"], 10, 64)
	used := int64(0)
	for _, e := range s.Files {
		if e["kind"] != "folder" {
			used += e.size()
		}
	}
	out := map[xml.Name]webdav.Property{}
	for name, value := range map[string]int64{"quota-used-bytes": used, "quota-available-bytes": max(total-used, 0)} {
		key := xml.Name{Space: "DAV:", Local: name}
		out[key] = webdav.Property{XMLName: key, InnerXML: []byte(strconv.FormatInt(value, 10))}
	}
	return out
}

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
