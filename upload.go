package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// writer is one file on its way to the server.
type writer struct {
	ctx       context.Context
	api       *client
	v         vars
	name, old string
	size, got int64
	onFail    func()

	// raw and multipart: the request reads what Write puts into the pipe
	pipe *io.PipeWriter
	done chan struct{}

	// chunks
	sent int64 // bytes handed to a chunk
	buf  []byte
	sum  hash.Hash
	last bool          // the final chunk was handed over
	prev chan struct{} // closed when the chunk before is through
	wg   sync.WaitGroup

	mu  sync.Mutex
	err error // the first failure
}

func (d drive) upload(ctx context.Context, parent node, name string, size int64, old string) (*writer, error) {
	up := d.api.cfg.Upload
	if up == nil {
		return nil, os.ErrPermission
	}
	w := &writer{ctx: ctx, api: d.api, name: name, old: old, size: size, sum: sha256.New(),
		v: vars{"name": name, "parent": parent.id, "size": strconv.FormatInt(size, 10), "replaces": old, "id": old, "upload": "", "offset": "", "sha256": ""}}
	if up.Mode != "chunks" {
		return w, w.stream()
	}
	out, err := d.api.call(ctx, up.op, w.v)
	if err != nil {
		return nil, err
	}
	d.api.forget()
	if w.v["upload"] = text(lookup(out, up.ID)); w.v["upload"] == "" {
		return nil, errors.New("api: no upload ID in the answer, check upload.id")
	}
	return w, nil
}

// stream starts the single request of a raw or multipart upload.
func (w *writer) stream() error {
	up := w.api.cfg.Upload
	method, target := w.v.target(up.Request)
	read, write := io.Pipe()
	var body io.Reader = read
	header := http.Header{"Content-Type": {"application/octet-stream"}}
	length := w.size
	if up.Mode == "multipart" {
		form, formWrite := io.Pipe()
		m := multipart.NewWriter(formWrite)
		header.Set("Content-Type", m.FormDataContentType())
		body, length = form, -1
		go func() {
			err := func() error {
				for name, value := range w.v.fields(up.Body) {
					if err := m.WriteField(name, text(value)); err != nil {
						return err
					}
				}
				field := up.Field
				if field == "" {
					field = "file"
				}
				part, err := m.CreateFormFile(field, w.name)
				if err != nil {
					return err
				}
				if _, err := io.Copy(part, read); err != nil {
					return err
				}
				return m.Close()
			}()
			formWrite.CloseWithError(err)
			read.CloseWithError(err)
		}()
	}
	if length == 0 {
		body = http.NoBody
	}
	req, err := w.api.request(w.ctx, method, target, body, header)
	if err != nil {
		return err
	}
	req.ContentLength = length
	w.pipe, w.done = write, make(chan struct{})
	go func() {
		defer close(w.done)
		res, err := w.api.send(req)
		if err != nil {
			w.fail(err)
		} else {
			io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
		}
		read.CloseWithError(errors.New("upload request is over"))
	}()
	return nil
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
	if w.got += int64(written); w.got > w.size {
		w.fail(errors.New("more data than announced"))
		return 0, w.failed()
	}
	if w.pipe != nil {
		if _, err := w.pipe.Write(p); err != nil {
			<-w.done
			w.fail(err)
			return 0, w.failed()
		}
		return written, nil
	}
	chunk := w.api.cfg.Upload.Chunk
	for len(p) > 0 {
		want := int(min(chunk, w.size-w.sent)) - len(w.buf)
		take := min(want, len(p))
		w.buf = append(w.buf, p[:take]...)
		w.sum.Write(p[:take])
		p = p[take:]
		if take == want {
			w.chunk()
		}
	}
	return written, w.failed()
}

// chunk hands the buffered piece to a goroutine; it blocks while all slots are
// busy. Pieces in flight together reach the server in any order.
func (w *writer) chunk() {
	data, offset := w.buf, w.sent
	w.buf, w.sent = nil, offset+int64(len(data))
	v := vars{}
	for name, value := range w.v {
		v[name] = value
	}
	v["offset"] = strconv.FormatInt(offset, 10)
	if w.sent == w.size {
		v["sha256"], w.last = hex.EncodeToString(w.sum.Sum(nil)), true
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
		method, target := v.target(w.api.cfg.Upload.Part)
		send := func() error {
			_, err := w.api.answer(w.ctx, method, target, data, http.Header{"Content-Type": {"application/octet-stream"}})
			return err
		}
		err := send()
		if err != nil && before != nil {
			// The server may have refused it for arriving before the one ahead.
			<-before
			if w.failed() == nil {
				err = send()
			}
		}
		if err != nil {
			w.fail(err)
		}
	}()
}

// Close finishes the upload; anything short of the announced size is dropped.
func (w *writer) Close() error {
	short := w.got != w.size
	if w.pipe != nil {
		if short {
			w.pipe.CloseWithError(io.ErrUnexpectedEOF) // abort the request
		} else {
			w.pipe.Close()
		}
		<-w.done
	} else {
		if !short && w.size == 0 && !w.last {
			w.chunk()
		}
		w.wg.Wait()
	}
	defer w.api.forget()
	err := w.failed()
	if err == nil && !short && (w.pipe != nil || w.last) {
		if w.old != "" && w.api.cfg.Overwrite == "delete-old" {
			return w.api.change(context.WithoutCancel(w.ctx), w.api.cfg.Delete, vars{"id": w.old})
		}
		return nil
	}
	if cancel := w.api.cfg.Upload.Cancel; w.pipe == nil && cancel != nil {
		// The request may be gone already; the cancel still has to arrive.
		ctx, stop := context.WithTimeout(context.WithoutCancel(w.ctx), 30*time.Second)
		defer stop()
		w.api.change(ctx, cancel, w.v)
	}
	if w.onFail != nil {
		w.onFail()
	}
	if err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (w *writer) Stat() (os.FileInfo, error) {
	return info{node{entry: entry{name: w.name, size: w.size, when: time.Now()}}}, nil
}
func (w *writer) Read([]byte) (int, error)           { return 0, os.ErrPermission }
func (w *writer) Seek(int64, int) (int64, error)     { return 0, os.ErrPermission }
func (w *writer) Readdir(int) ([]fs.FileInfo, error) { return nil, os.ErrPermission }
