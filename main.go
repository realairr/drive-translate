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
	"syscall"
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
// the source must be there, neither path may hold the other and the config must
// have the operation. Without this a request that is bound to fail would still send the target to the trash.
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
	n, err := d.movable(r.Context(), from)
	if cfg := d.api.cfg; err == nil && (r.Method == "MOVE" && cfg.Move == nil ||
		r.Method == "COPY" && cfg.Copy == nil && (n.dir || cfg.Upload == nil)) {
		err = os.ErrPermission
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

const usage = `usage:
  drive-translate [flags] mount [drive letter or folder]
  drive-translate [flags] autostart [off]
  drive-translate [flags] serve`

func run() error {
	configPath := flag.String("config", "", "config file (default: config.json in the user config folder)")
	addr := flag.String("addr", "127.0.0.1:0", "local WebDAV address")
	rclone := flag.String("rclone", "rclone", "path of the rclone binary")
	background := flag.Bool("background", false, "log to drive.log and wait for the network (used by autostart)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	command := flag.Arg(0)
	if flag.NArg() > 2 || command != "mount" && command != "autostart" && command != "serve" {
		flag.Usage()
		os.Exit(2)
	}
	if command == "autostart" && flag.Arg(1) == "off" {
		return autostartOff()
	}
	output := os.Stderr
	if *background {
		file, err := configFile("drive.log")
		if err != nil {
			return err
		}
		// Left open on purpose: the final error is written after run returns.
		if output, err = os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600); err != nil {
			return err
		}
		log.SetOutput(output)
	}
	path := *configPath
	if path == "" {
		var err error
		if path, err = configFile("config.json"); err != nil {
			return err
		}
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	target := cfg.Mount
	if command == "mount" && flag.Arg(1) != "" {
		target = flag.Arg(1)
	}
	if command != "serve" && target == "" {
		return errors.New("no mount point: set \"mount\" in the config or give it after the command")
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("-addr must be a loopback address such as 127.0.0.1:8765")
	}
	api := newClient(cfg)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := drive{api}
	check := func() error { // fail now if the config or key is wrong
		for _, id := range cfg.Roots {
			_, err := api.list(ctx, id)
			return err
		}
		return nil
	}
	err = check()
	// At sign-in the network may not be up yet.
	for until := time.Now().Add(10 * time.Minute); *background && errors.As(err, new(*url.Error)) && time.Now().Before(until) && ctx.Err() == nil; {
		time.Sleep(10 * time.Second)
		err = check()
	}
	if err != nil {
		return err
	}
	if command == "autostart" {
		return autostartOn(*configPath, *rclone)
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	token := rand.Text()
	local := "http://" + listener.Addr().String()
	web := &http.Server{Handler: handler(d, token)}
	failed := make(chan error, 1)
	go func() { failed <- web.Serve(listener) }()
	defer api.flush()
	if command == "serve" {
		fmt.Printf("WebDAV: %s\nuser: drive\npassword: %s\n", local, token)
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			return err
		}
	}
	cmd := exec.CommandContext(ctx, *rclone, rcloneArgs(runtime.GOOS, target, cfg.Cache)...)
	cmd.Env = append(os.Environ(), "RCLONE_WEBDAV_URL="+local, "RCLONE_WEBDAV_BEARER_TOKEN="+token)
	cmd.Stdout, cmd.Stderr = output, output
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
