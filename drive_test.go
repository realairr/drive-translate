package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// row is one entry of the fake server.
type row = map[string]string

type state struct {
	User  row   `json:"user"`
	Files []row `json:"files"`
}

// fakeServer is just enough of an API that takes uploads in chunks.
func fakeServer() (*httptest.Server, map[string][]byte) {
	data := map[string][]byte{}
	files := []row{}
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := row{}
		switch op := strings.TrimPrefix(r.URL.Path, "/"); op {
		case "state":
			json.NewEncoder(w).Encode(state{User: row{"quota": "1000"}, Files: files})
		case "upload":
			json.NewDecoder(r.Body).Decode(&p)
			id := "f" + strconv.Itoa(len(files))
			files = append(files, row{"id": id, "parent": p["parent"], "name": p["name"], "size": p["size"], "kind": "upload", "trash": "0", "access": "private", "replaces": p["replaces"]})
			json.NewEncoder(w).Encode(row{"id": id})
		case "part", "cancel":
			id := r.URL.Query().Get("id")
			if op == "cancel" {
				json.NewDecoder(r.Body).Decode(&p)
				id = p["id"]
			} else {
				body, _ := io.ReadAll(r.Body)
				// Unlike the server, refuse early chunks at once: the retry path.
				if r.URL.Query().Get("offset") != strconv.Itoa(len(data[id])) {
					http.Error(w, "Refresh upload position", http.StatusBadRequest)
					return
				}
				data[id] = append(data[id], body...)
			}
			for i, f := range files {
				if f["id"] != id {
					continue
				}
				if op == "cancel" {
					files = append(files[:i], files[i+1:]...)
					break
				}
				if strconv.Itoa(len(data[id])) == f["size"] {
					f["kind"] = "file"
					for _, old := range files {
						if old["id"] == f["replaces"] {
							old["trash"], f["access"] = "1", old["access"]
						}
					}
				}
			}
			w.Write([]byte("{}"))
		case "share":
			files[len(files)-1]["access"] = "public"
			w.Write([]byte("{}"))
		case "delete":
			json.NewDecoder(r.Body).Decode(&p)
			for _, f := range files {
				if f["id"] == p["id"] {
					f["trash"] = "1"
				}
			}
			w.Write([]byte("{}"))
		case "download":
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(data[r.URL.Query().Get("id")])))
		default:
			http.Error(w, "unknown", http.StatusBadRequest)
		}
	})), data
}

// testClient uses the storage example, so the example stays right.
func testClient(t *testing.T, url string) *client {
	t.Helper()
	cfg, err := loadConfig("examples/chunks.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.URL = url
	cfg.Roots = map[string]string{"files": "", "public": "listed"}
	return newClient(cfg)
}

func TestDrive(t *testing.T) {
	remote, _ := fakeServer()
	defer remote.Close()
	local := httptest.NewServer(handler(drive{testClient(t, remote.URL)}, "token"))
	defer local.Close()
	call := func(method, path, token string, body io.Reader, length int64) (int, string) {
		req, _ := http.NewRequest(method, local.URL+path, body)
		req.ContentLength = length
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Depth", "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	if code, _ := call("PROPFIND", "/", "wrong", nil, 0); code != 401 {
		t.Fatal("no token", code)
	}
	if _, body := call("PROPFIND", "/", "token", nil, 0); !strings.Contains(body, "/public/") || !strings.Contains(body, "/files/") {
		t.Fatal("layout", body)
	}
	if code, body := call("PUT", "/files/a.txt", "token", strings.NewReader("hello"), 5); code != 201 {
		t.Fatal("put", code, body)
	}
	if _, body := call("GET", "/files/a.txt", "token", nil, 0); body != "hello" {
		t.Fatal("get", body)
	}
	// The body ends before the announced length: nothing may appear.
	call("PUT", "/files/cut.txt", "token", strings.NewReader("he"), 50)
	if code, _ := call("GET", "/files/cut.txt", "token", nil, 0); code != 404 {
		t.Fatal("cut upload became a file", code)
	}
	if code, _ := call("DELETE", "/public", "token", nil, 0); code == 204 {
		t.Fatal("removed a folder of the layout")
	}
}

func TestMacUsesNFS(t *testing.T) {
	if rcloneArgs("darwin", "x", "1G")[0] != "nfsmount" || rcloneArgs("linux", "x", "1G")[0] != "mount" {
		t.Fatal("mount command")
	}
}

// A COPY or MOVE that cannot succeed leaves the target where it is.
func TestOverwriteKeepsTargetOnBadRequest(t *testing.T) {
	remote, _ := fakeServer()
	defer remote.Close()
	local := httptest.NewServer(handler(drive{testClient(t, remote.URL)}, "token"))
	defer local.Close()
	call := func(method, path, to string, body string) (int, string) {
		req, _ := http.NewRequest(method, local.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		if to != "" {
			req.Header.Set("Destination", local.URL+to)
			req.Header.Set("Overwrite", "T")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	const file = "/files/a.txt"
	if code, body := call("PUT", file, "", "hello"); code != 201 {
		t.Fatal("put", code, body)
	}
	for _, c := range []struct{ method, from, to string }{
		{"MOVE", "/files/missing", file},
		{"COPY", "/files/missing", file},
		{"COPY", file, file},
		{"COPY", file, file + "/"},
		{"MOVE", file, file + "/"},
		{"MOVE", "/public", file},
		{"COPY", "/public", file},
		{"MOVE", file + "/x", file},
	} {
		if code, _ := call(c.method, c.from, c.to, ""); code < 400 {
			t.Fatal("accepted", c, code)
		}
		if code, body := call("GET", file, "", ""); code != 200 || body != "hello" {
			t.Fatal("target gone", c, code, body)
		}
	}
}

func TestRetryWaitIsCapped(t *testing.T) {
	for header, want := range map[string]time.Duration{"": time.Second, "-5": time.Second, "7": 7 * time.Second, "999999999999": maxWait} {
		if got := retryWait(header); got != want {
			t.Fatal(header, got)
		}
	}
}

// A server that stalls or sends too much ends in an error, not in a hang.
func TestReplyLimits(t *testing.T) {
	stall := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "big") {
			w.Write([]byte(`{"name":"` + strings.Repeat("x", 1000) + `"}`))
			return
		}
		w.Write([]byte(`{`))
		w.(http.Flusher).Flush()
		<-stall
	}))
	defer server.Close()
	defer close(stall)
	c := newClient(&config{URL: server.URL})
	c.timeout, c.limit = 200*time.Millisecond, 100
	began := time.Now()
	if _, err := c.call(t.Context(), op{Request: "GET slow"}, nil); err == nil || time.Since(began) > 10*time.Second {
		t.Fatal("stalled answer", err)
	}
	if _, err := c.call(t.Context(), op{Request: "GET big"}, nil); err == nil {
		t.Fatal("oversized answer")
	}
}

// Chunks go side by side; one that arrives too early is sent again.
func TestParallelChunks(t *testing.T) {
	remote, data := fakeServer()
	defer remote.Close()
	local := httptest.NewServer(handler(drive{testClient(t, remote.URL)}, "token"))
	defer local.Close()
	big := strings.Repeat("0123456789abcdef", 3<<20) // 48 MB, six chunks
	req, _ := http.NewRequest("PUT", local.URL+"/files/big", strings.NewReader(big))
	req.Header.Set("Authorization", "Bearer token")
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 201 || string(data["f0"]) != big {
		t.Fatal(err, res.StatusCode, len(data["f0"]))
	}
}

// A shared file that is deleted and written again, or replaced by a rename,
// hands its link to the new version. Left alone, it is deleted.
func TestSharedFileKeepsLink(t *testing.T) {
	remote, _ := fakeServer()
	defer remote.Close()
	api := testClient(t, remote.URL)
	api.holdFor = 300 * time.Millisecond
	local := httptest.NewServer(handler(drive{api}, "token"))
	defer local.Close()
	call := func(method, path, to, body string) int {
		req, _ := http.NewRequest(method, local.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		if to != "" {
			req.Header.Set("Destination", local.URL+to)
			req.Header.Set("Overwrite", "T")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	find := func(name string) *entry {
		api.forget()
		got, err := api.list(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range got.entries {
			if e.name == name {
				return &e
			}
		}
		return nil
	}
	share := func() { api.change(t.Context(), &op{Request: "POST share"}, nil) }
	const file = "/files/a.txt"

	call("PUT", file, "", "one")
	share()
	if call("DELETE", file, "", "") != 204 || find("a.txt") != nil {
		t.Fatal("deleted file still shows")
	}
	call("PUT", file, "", "two")
	if e := find("a.txt"); e == nil || !e.shared {
		t.Fatal("delete and write lost the link", e)
	}

	call("PUT", "/files/a.tmp", "", "three")
	if code := call("MOVE", "/files/a.tmp", file, ""); code >= 300 {
		t.Fatal("move", code)
	}
	if e := find("a.txt"); e == nil || !e.shared || e.size != 5 || find("a.tmp") != nil {
		t.Fatal("rename over a shared file lost the link", e)
	}

	call("DELETE", file, "", "")
	time.Sleep(time.Second)
	api.holdMu.Lock()
	waiting := len(api.held)
	api.holdMu.Unlock()
	if waiting != 0 || find("a.txt") != nil {
		t.Fatal("held file was never deleted")
	}
}

func TestStartupFiles(t *testing.T) {
	args := []string{"/opt/a b/drive-translate", "mount", "/home/x/My $drive%"}
	if _, unit := startupFile("linux", "/home/x", args); !strings.Contains(unit, `"/opt/a b/drive-translate" "mount" "/home/x/My $$drive%%"`) {
		t.Fatal(unit)
	}
	if file, plist := startupFile("darwin", "/Users/x", []string{"a<b"}); !strings.HasSuffix(file, ".plist") || !strings.Contains(plist, "<string>a&lt;b</string>") {
		t.Fatal(file, plist)
	}
	if got := windowsCommand([]string{`C:\x y\d.exe`, "S:"}); got != `conhost.exe --headless "C:\x y\d.exe" "S:"` {
		t.Fatal(got)
	}
}

// Root names with slashes make a tree, and a folder mounted there leaves its
// usual place.
func TestNestedRoots(t *testing.T) {
	remote, _ := fakeServer()
	defer remote.Close()
	api := testClient(t, remote.URL)
	d := drive{api}
	api.cfg.Roots = map[string]string{"s/users/me": "", "s/public": "listed", "s/kept": "f0"}
	if err := api.change(t.Context(), &op{Request: "POST upload", Body: map[string]any{"name": "kept", "size": "0"}}, vars{}); err != nil {
		t.Fatal(err)
	}
	api.change(t.Context(), &op{Request: "POST part?id=f0&offset=0"}, vars{})
	names := func(path string) string {
		n, err := d.find(t.Context(), path)
		if err != nil {
			t.Fatal(path, err)
		}
		inside, _ := d.children(t.Context(), n)
		var out []string
		for _, c := range inside {
			out = append(out, c.name)
		}
		return strings.Join(out, " ")
	}
	if names("/") != "s" || names("/s") != "kept public users" || names("/s/users") != "me" || names("/s/users/me") != "" {
		t.Fatal(names("/"), "|", names("/s"), "|", names("/s/users/me"))
	}
	if _, err := d.movable(t.Context(), "/s/users"); err == nil {
		t.Fatal("a folder of the layout can be moved")
	}
}
