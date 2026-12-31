package main

// The whole server side is described by a JSON file: where the API is, how to
// call each operation and which fields of a listing mean what.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

type op struct {
	Request string         `json:"request"` // "METHOD path?query" below url
	Body    map[string]any `json:"body"`    // sent as JSON
}

type listOp struct {
	op
	Items  string            `json:"items"`  // where the array is, e.g. "data.files"; empty: the answer itself
	Fields map[string]string `json:"fields"` // id, name, parent, size, modified, dir
	Skip   []string          `json:"skip"`   // entries to hide, "field=value" or "field!=value"
	Link   string            `json:"link"`   // condition of a file that has a public link
	Quota  string            `json:"quota"`  // where the total space is in the answer
}

type uploadOp struct {
	op
	Mode     string `json:"mode"`     // raw, multipart or chunks
	Field    string `json:"field"`    // multipart: name of the file field
	ID       string `json:"id"`       // chunks: where the answer to request has the upload ID
	Part     string `json:"part"`     // chunks: request for one piece
	Cancel   *op    `json:"cancel"`   // chunks: drops an unfinished upload
	Chunk    int64  `json:"chunk"`    // chunks: bytes per piece
	Parallel int    `json:"parallel"` // chunks: pieces in flight
}

type config struct {
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers"`
	Mount    string            `json:"mount"` // drive letter or folder
	Cache    string            `json:"cache"` // limit of the rclone cache
	Roots    map[string]string `json:"roots"` // top folder name to parent ID
	List     listOp            `json:"list"`
	Download op                `json:"download"`
	// Without an operation the drive cannot do it; copy falls back to
	// downloading and uploading.
	Upload *uploadOp `json:"upload"`
	Mkdir  *op       `json:"mkdir"`
	Move   *op       `json:"move"`
	Copy   *op       `json:"copy"`
	Delete *op       `json:"delete"`
	// "delete-old": the server keeps both files on upload, so remove the old
	// one afterwards. Leave empty when an upload replaces by itself.
	Overwrite string `json:"overwrite"`
}

func parseConfig(data []byte) (*config, error) {
	c := &config{Cache: "5G"}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a misspelled key must not pass silently
	if err := dec.Decode(c); err != nil {
		return nil, err
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.Scheme != "https" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("url must use https, the key travels with every request")
	}
	if c.List.Request == "" || c.Download.Request == "" || c.List.Fields["id"] == "" || c.List.Fields["name"] == "" {
		return nil, errors.New("list (with fields id and name) and download are required")
	}
	if up := c.Upload; up != nil {
		switch up.Mode {
		case "raw", "multipart":
		case "chunks":
			if up.Part == "" || up.ID == "" || up.Chunk <= 0 {
				return nil, errors.New("upload mode chunks needs id, part and chunk")
			}
			up.Parallel = max(up.Parallel, 1)
		default:
			return nil, fmt.Errorf("upload mode %q", up.Mode)
		}
	}
	for name := range c.Roots {
		for other := range c.Roots {
			if len(c.Roots) > 1 && (name == "" || strings.HasPrefix(other, name+"/")) {
				return nil, fmt.Errorf("roots: %q cannot hold %q", name, other)
			}
		}
	}
	if len(c.Roots) == 0 {
		c.Roots = map[string]string{"": ""}
	}
	return c, nil
}

func loadConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w (see examples in the repository)", err)
	}
	c, err := parseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

type vars map[string]string

// expand fills the placeholders in one pass: a file may be called "{size}".
func (v vars) expand(s string) string {
	var pairs []string
	for name, value := range v {
		pairs = append(pairs, "{"+name+"}", value)
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// target turns a request template into a method and a relative URL. Query
// parameters that come out empty are left out.
func (v vars) target(request string) (string, string) {
	method, rest, _ := strings.Cut(request, " ")
	path, query, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "?")
	for name, value := range v {
		path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(value))
	}
	values := url.Values{}
	for _, pair := range strings.Split(query, "&") {
		key, value, _ := strings.Cut(pair, "=")
		if value = v.expand(value); key != "" && value != "" {
			values.Set(key, value)
		}
	}
	if len(values) > 0 {
		path += "?" + values.Encode()
	}
	return method, path
}

// fields fills a body; a placeholder that comes out empty drops its field.
func (v vars) fields(body map[string]any) map[string]any {
	out := map[string]any{}
	for name, value := range body {
		if text, ok := value.(string); ok {
			if value = v.expand(text); value == "" && text != "" {
				continue
			}
		}
		out[name] = value
	}
	return out
}

// uses reports whether an upload template mentions the placeholder.
func (u *uploadOp) uses(name string) bool {
	data, _ := json.Marshal(u)
	return bytes.Contains(data, []byte("{"+name+"}"))
}

// lookup follows a dotted path in a decoded answer.
func lookup(value any, path string) any {
	if path == "" {
		return value
	}
	for _, part := range strings.Split(path, ".") {
		object, _ := value.(map[string]any)
		value = object[part]
	}
	return value
}

func text(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

// matches evaluates "field=value", "field!=value" or a truthy field name.
func matches(item map[string]any, condition string) bool {
	if field, value, ok := strings.Cut(condition, "!="); ok {
		return text(lookup(item, field)) != value
	}
	if field, value, ok := strings.Cut(condition, "="); ok {
		return text(lookup(item, field)) == value
	}
	got := text(lookup(item, condition))
	return got != "" && got != "false" && got != "0"
}
