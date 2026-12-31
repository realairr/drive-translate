// drive-translate turns an HTTP file API into a local WebDAV server and
// mounts it as a drive with rclone.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/net/webdav"
)

// handler serves WebDAV to callers that know the token.
func handler(d drive, token string) http.Handler {
	dav := &webdav.Handler{FileSystem: d, LockSystem: webdav.NewMemLS(), Logger: func(r *http.Request, err error) {
		if err != nil && !os.IsNotExist(err) {
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
		}
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Any program or web page on this machine can reach the port.
		given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, password, ok := r.BasicAuth(); ok {
			given = password
		}
		if subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="drive-translate"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodPut:
			r = r.WithContext(context.WithValue(r.Context(), sizeKey{}, r.ContentLength))
		case "COPY", "MOVE":
			to, ok := destination(w, r, d)
			if !ok {
				return
			}
			if r.Method == "COPY" {
				copyEntry(w, r, d, to)
				return
			}
		}
		dav.ServeHTTP(w, r)
	})
}

// destination checks a COPY or MOVE before anything at the target is removed:
// the source must be there and neither path may hold the other. Without this a
// request that is bound to fail would still send the target to the trash.
func destination(w http.ResponseWriter, r *http.Request, d drive) (string, bool) {
	to, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || to.Path == "" {
		http.Error(w, "Bad destination", http.StatusBadRequest)
		return "", false
	}
	under := func(a, b string) bool { return strings.HasPrefix(a, strings.TrimSuffix(b, "/")+"/") }
	from, target := path.Clean("/"+r.URL.Path), path.Clean("/"+to.Path)
	if from == target || under(from, target) || under(target, from) {
		http.Error(w, "Source and destination overlap", http.StatusForbidden)
		return "", false
	}
	if r.Method == "MOVE" {
		_, err = d.movable(r.Context(), from)
	} else {
		err = d.copyable(r.Context(), from)
	}
	switch {
	case os.IsNotExist(err):
		http.Error(w, "Not found", http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusForbidden)
	}
	return to.Path, err == nil
}

// copyEntry replaces the library's COPY, which would download and upload again.
func copyEntry(w http.ResponseWriter, r *http.Request, d drive, to string) {
	status := http.StatusCreated
	if _, err := d.Stat(r.Context(), to); err == nil {
		if r.Header.Get("Overwrite") == "F" {
			http.Error(w, "Exists", http.StatusPreconditionFailed)
			return
		}
		if err := d.RemoveAll(r.Context(), to); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		status = http.StatusNoContent
	}
	if err := d.Copy(r.Context(), r.URL.Path, to); err != nil {
		log.Printf("COPY %s: %v", r.URL.Path, err)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	w.WriteHeader(status)
}

// configFile is a path inside the user's drive-translate folder.
func configFile(name string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "drive-translate", name), nil
}

// saved reads a setting from the config folder, asking for it the first time.
func saved(name, prompt string) (string, error) {
	file, err := configFile(name)
	if err != nil {
		return "", err
	}
	if data, err := os.ReadFile(file); err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	fmt.Print(prompt + ": ")
	var value string
	if _, err := fmt.Scanln(&value); err != nil || value == "" {
		return "", fmt.Errorf("no %s", name)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(file, []byte(value+"\n"), 0600); err != nil {
		return "", err
	}
	fmt.Println("Saved to", file)
	return value, nil
}

// loadKey takes the API key from DRIVE_KEY or the key file.
func loadKey() (string, error) {
	if key := os.Getenv("DRIVE_KEY"); key != "" {
		os.Unsetenv("DRIVE_KEY") // rclone does not need it and must not inherit it
		return key, nil
	}
	return saved("key", "API key")
}

// rcloneArgs builds the mount command. macOS uses the built-in NFS client, so
// it needs no kernel extension.
func rcloneArgs(system, target, cache string) []string {
	command := "mount"
	if system == "darwin" {
		command = "nfsmount"
	}
	args := []string{command, ":webdav:", target,
		"--vfs-cache-mode", "writes", "--vfs-cache-max-size", cache, "--dir-cache-time", "10s"}
	if system == "windows" {
		args = append(args, "--volname", "Drive")
	}
	return args
}

func run() error {
	server := flag.String("server", "", "API base URL (asked once and saved)")
	addr := flag.String("addr", "127.0.0.1:0", "local WebDAV address")
	cache := flag.String("cache", "5G", "limit of the local rclone cache")
	rclone := flag.String("rclone", "rclone", "path of the rclone binary")
	logFile := flag.String("log", "", "write messages to this file")
	wait := flag.Duration("wait", 0, "keep trying this long while the server is unreachable")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage:\n  drive-translate [flags] mount <drive letter or folder>\n  drive-translate [flags] autostart <drive letter or folder> | off\n  drive-translate [flags] serve")
		flag.PrintDefaults()
	}
	flag.Parse()
	mount := flag.Arg(0) == "mount" && flag.NArg() == 2
	auto := flag.Arg(0) == "autostart" && flag.NArg() == 2
	if !mount && !auto && !(flag.Arg(0) == "serve" && flag.NArg() == 1) {
		flag.Usage()
		os.Exit(2)
	}
	if auto && flag.Arg(1) == "off" {
		return autostartOff()
	}
	output := os.Stderr
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		output = f
		log.SetOutput(f)
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("-addr must be a loopback address such as 127.0.0.1:8765")
	}
	if *server == "" {
		if *server, err = saved("server", "API base URL (https://...)"); err != nil {
			return err
		}
	}
	if u, err := url.Parse(*server); err != nil || u.Scheme != "https" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return fmt.Errorf("-server must use https, the key travels with every request")
	}
	key, err := loadKey()
	if err != nil {
		return err
	}
	api := newClient(*server, key)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	who, err := api.state(ctx) // fail now if the key or address is wrong
	// At sign-in the network may not be up yet.
	for until := time.Now().Add(*wait); errors.As(err, new(*url.Error)) && time.Now().Before(until) && ctx.Err() == nil; {
		time.Sleep(10 * time.Second)
		who, err = api.state(ctx)
	}
	if err != nil {
		return err
	}
	if auto {
		return autostartOn(flag.Arg(1), *server, *cache, *rclone)
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	token := rand.Text()
	local := "http://" + listener.Addr().String()
	web := &http.Server{Handler: handler(drive{api}, token)}
	failed := make(chan error, 1)
	go func() { failed <- web.Serve(listener) }()
	log.Printf("signed in as %s (public directory: %v)", who.User["login"], who.Root)
	if !mount {
		fmt.Printf("WebDAV: %s\nuser: drive\npassword: %s\n", local, token)
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			return err
		}
	}
	defer api.flush()
	cmd := exec.CommandContext(ctx, *rclone, rcloneArgs(runtime.GOOS, flag.Arg(1), *cache)...)
	cmd.Env = append(os.Environ(), "RCLONE_WEBDAV_URL="+local, "RCLONE_WEBDAV_BEARER_TOKEN="+token)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if *logFile != "" {
		cmd.Stdout, cmd.Stderr = output, output
	}
	// Ctrl+C reaches rclone by itself; let it unmount instead of killing it.
	cmd.Cancel = func() error { return nil }
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("rclone: %w", err)
	}
	return nil
}

func main() {
	log.SetFlags(log.Ltime)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
