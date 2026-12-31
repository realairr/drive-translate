package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// An operation the config does not have must not cost the file at the target.
func TestMissingOperationKeepsTarget(t *testing.T) {
	remote, _ := fakeServer()
	defer remote.Close()
	api := testClient(t, remote.URL)
	local := httptest.NewServer(handler(drive{api}, "token"))
	defer local.Close()
	call := func(method, path, to, body string) (int, string) {
		req, _ := http.NewRequest(method, local.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		if to != "" {
			req.Header.Set("Overwrite", "T")
			req.Header.Set("Destination", local.URL+to)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	call("PUT", "/files/a.txt", "", "source")
	call("PUT", "/files/b.txt", "", "target")
	api.cfg.Move, api.cfg.Copy = nil, nil
	upload := api.cfg.Upload
	for _, method := range []string{"MOVE", "COPY"} {
		api.cfg.Upload = nil
		if code, _ := call(method, "/files/a.txt", "/files/b.txt", ""); code != http.StatusForbidden {
			t.Error(method, code)
		}
		api.cfg.Upload = upload
		if _, body := call("GET", "/files/b.txt", "", ""); body != "target" {
			t.Errorf("%s lost the target: %q", method, body)
		}
	}
}

func TestPlaceholdersInNamesStay(t *testing.T) {
	name := "{size} {parent} {id}.txt"
	for range 50 { // the order of a map differs between runs
		if got := (vars{"name": name, "size": "5", "parent": "p", "id": "i"}).expand("{name}"); got != name {
			t.Fatal(got)
		}
	}
}

func TestKeyStaysWithItsHost(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-Api-Key")
		io.WriteString(w, "content")
	}))
	defer other.Close()
	var kept string
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "away":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "near":
			http.Redirect(w, r, "/download?id=here", http.StatusFound)
		default:
			kept = r.Header.Get("X-Api-Key")
		}
	}))
	defer own.Close()
	api := testClient(t, own.URL)
	api.cfg.Headers = map[string]string{"X-Api-Key": "secret"}
	for _, id := range []string{"away", "near"} {
		body, err := api.download(context.Background(), id, 0)
		if err != nil {
			t.Fatal(err)
		}
		body.Close()
	}
	if leaked != "" || kept != "secret" {
		t.Fatalf("other host got %q, own host %q", leaked, kept)
	}
}

// A deleted file with a public link must really go away, or show up again.
func TestHeldFilesDoNotStayHidden(t *testing.T) {
	rows := []row{
		{"id": "one", "name": "a.txt", "size": "1", "kind": "file", "trash": "0", "access": "public"},
		{"id": "two", "name": "a.txt", "size": "1", "kind": "file", "trash": "0", "access": "public"},
		{"id": "locked", "name": "b.txt", "size": "1", "kind": "file", "trash": "0", "access": "public"},
	}
	var mu sync.Mutex
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/state" {
			json.NewEncoder(w).Encode(state{User: row{}, Files: rows})
			return
		}
		p := row{}
		json.NewDecoder(r.Body).Decode(&p)
		if p["id"] == "locked" {
			http.Error(w, "read-only key", http.StatusForbidden)
			return
		}
		for _, f := range rows {
			if f["id"] == p["id"] {
				f["trash"] = "1"
			}
		}
		w.Write([]byte("{}"))
	}))
	defer remote.Close()
	api := testClient(t, remote.URL)
	api.holdFor = 50 * time.Millisecond
	d, ctx := drive{api}, context.Background()
	for _, name := range []string{"/files/a.txt", "/files/a.txt", "/files/b.txt"} {
		if err := d.RemoveAll(ctx, name); err != nil {
			t.Fatal(name, err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	if rows[0]["trash"] != "1" || rows[1]["trash"] != "1" {
		t.Error("a file of the same name was forgotten", rows)
	}
	mu.Unlock()
	if _, err := d.Stat(ctx, "/files/b.txt"); err != nil {
		t.Error("the server kept the file but the drive hides it:", err)
	}
}
