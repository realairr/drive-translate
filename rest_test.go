package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The second example: a per-folder listing, whole-file uploads, no server copy.
func TestRestConfig(t *testing.T) {
	type file struct{ name, folder, data string }
	files := map[string]file{}
	var mu sync.Mutex
	next := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer PUT-YOUR-KEY-HERE" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		id, _ := strings.CutPrefix(r.URL.Path, "/files/")
		switch {
		case r.Method == "GET" && r.URL.Path == "/files":
			data := []any{}
			for id, f := range files {
				if f.folder == r.URL.Query().Get("folder") {
					data = append(data, map[string]any{"id": id, "name": f.name, "size": len(f.data), "type": "file"})
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
		case r.Method == "POST" || r.Method == "PUT":
			part, header, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			next++
			files[fmt.Sprint(next)] = file{header.Filename, r.FormValue("folder"), string(data)}
		case r.Method == "GET":
			io.WriteString(w, files[strings.TrimSuffix(id, "/content")].data)
		case r.Method == "DELETE":
			delete(files, id)
		default:
			http.Error(w, "unknown", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cfg, err := loadConfig("examples/rest.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.URL = server.URL
	local := httptest.NewServer(handler(drive{newClient(cfg)}, "token"))
	defer local.Close()
	call := func(method, path, to string, body io.Reader, length int64) (int, string) {
		req, _ := http.NewRequest(method, local.URL+path, body)
		req.ContentLength = length
		req.Header.Set("Authorization", "Bearer token")
		if to != "" {
			req.Header.Set("Destination", local.URL+to)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	put := func(path, data string) int {
		code, _ := call("PUT", path, "", strings.NewReader(data), int64(len(data)))
		return code
	}
	if put("/a.txt", "one") != 201 || put("/a.txt", "second") != 201 || len(files) != 1 {
		t.Fatal("overwrite", files)
	}
	if _, body := call("GET", "/a.txt", "", nil, 0); body != "second" {
		t.Fatal("get", body)
	}
	call("PUT", "/cut.txt", "", strings.NewReader("he"), 50)
	if len(files) != 1 {
		t.Fatal("cut upload became a file", files)
	}
	// The listing has no parent field and there is no copy operation.
	if code, body := call("COPY", "/a.txt", "/b.txt", nil, 0); code != 201 || len(files) != 2 {
		t.Fatal("copy", code, body, files)
	}
	if code, _ := call("DELETE", "/a.txt", "", nil, 0); code != 204 || len(files) != 1 {
		t.Fatal("delete", code, files)
	}
}

func TestConfigIsChecked(t *testing.T) {
	for _, bad := range []string{
		`{"url":"http://example.com","list":{"request":"GET f","fields":{"id":"id","name":"n"}},"download":{"request":"GET f/{id}"}}`,
		`{"url":"https://example.com"}`,
		`{"url":"https://example.com","lsit":{}}`,
	} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
