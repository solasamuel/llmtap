// Package probe asks a llama-server which model it is serving.
//
// The answer comes from GET /props and GET /v1/models. Everything in it
// is text from another program: it is bounded, stripped of control
// characters, and the model file's directory is dropped as it is parsed,
// so that only the base name can ever be stored or logged.
package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/solasamuel/llmtap/internal/model"
)

const (
	maxBody  = 4 << 20 // a chat template is a few kilobytes; props with one is far below this
	maxField = 256     // runes kept of a name, a file name or a build
	timeout  = 5 * time.Second
)

// Reading is what a llama-server said about itself.
type Reading struct {
	Identity   model.ServedModel
	TotalSlots int // generations it runs at once; 0 when not reported
	Context    int // context size in tokens; 0 when not reported

	// modelPath is the path the server gave, kept only long enough to
	// hash the file. It is unexported so that it cannot be stored.
	modelPath string
}

// clean bounds a field and removes control characters from it.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxField {
		s = string(r[:maxField])
	}
	return strings.TrimSpace(s)
}

// baseName is the last element of a path written for any system: the
// server may run where paths use backslashes.
func baseName(path string) string {
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		path = path[i+1:]
	}
	return clean(path)
}

// Parse reads the bodies of /props and /v1/models.
func Parse(props, models []byte) (Reading, error) {
	var p struct {
		ModelPath    string `json:"model_path"`
		ChatTemplate string `json:"chat_template"`
		BuildInfo    string `json:"build_info"`
		TotalSlots   int    `json:"total_slots"`
		Defaults     struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.Unmarshal(props, &p); err != nil {
		return Reading{}, errors.New("/props is not a JSON object")
	}
	var m struct {
		Data []struct {
			ID   string `json:"id"`
			Meta *struct {
				NParams *int64 `json:"n_params"`
				Size    *int64 `json:"size"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(models, &m); err != nil {
		return Reading{}, errors.New("/v1/models is not a JSON object")
	}
	if len(m.Data) == 0 {
		return Reading{}, errors.New("/v1/models lists no model")
	}
	file := baseName(p.ModelPath)
	if file == "" {
		return Reading{}, errors.New("/props names no model file")
	}
	template := sha256.Sum256([]byte(p.ChatTemplate))
	r := Reading{
		Identity: model.ServedModel{
			ServedName: clean(m.Data[0].ID), FileBase: file, Build: clean(p.BuildInfo),
			ChatTemplateSHA256: hex.EncodeToString(template[:]),
		},
		TotalSlots: max(p.TotalSlots, 0), Context: max(p.Defaults.NCtx, 0), modelPath: p.ModelPath,
	}
	if meta := m.Data[0].Meta; meta != nil {
		if meta.Size != nil && *meta.Size >= 0 {
			r.Identity.FileSize = meta.Size
		}
		if meta.NParams != nil && *meta.NParams >= 0 {
			r.Identity.NParams = meta.NParams
		}
	}
	return r, nil
}

// Reader reads identities over HTTP.
type Reader struct {
	Client *http.Client // nil: a client with a short timeout
	// Transport is the transport of that client. Nil: the default one.
	Transport http.RoundTripper
	Log       *slog.Logger // nil: nothing is logged
	// Key is sent as a bearer token when the server asks for one.
	Key string
	// HashFile adds the SHA-256 of the model file, cached under StateDir.
	// A file that cannot be read leaves the hash empty.
	HashFile bool
	StateDir string

	mu     sync.Mutex
	warned map[string]bool // model files already warned about
}

func (r *Reader) get(ctx context.Context, upstream *url.URL, path string) ([]byte, error) {
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: timeout, Transport: r.Transport}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.JoinPath(path).String(), nil)
	if err != nil {
		return nil, err
	}
	if r.Key != "" {
		req.Header.Set("Authorization", "Bearer "+r.Key)
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the URL, which may carry user information
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s: %w", path, err)
	case len(body) > maxBody:
		return nil, fmt.Errorf("%s: the reply is larger than %d bytes", path, maxBody)
	}
	return body, nil
}

// Read asks the server at upstream what it is serving. Nothing the server
// says is followed: no path in the reply is opened except the model file,
// and only when HashFile is set.
func (r *Reader) Read(ctx context.Context, upstream *url.URL) (Reading, error) {
	props, err := r.get(ctx, upstream, "/props")
	if err != nil {
		return Reading{}, err
	}
	models, err := r.get(ctx, upstream, "/v1/models")
	if err != nil {
		return Reading{}, err
	}
	reading, err := Parse(props, models)
	if err != nil {
		return Reading{}, err
	}
	if r.HashFile {
		sum, err := HashFile(r.StateDir, reading.modelPath)
		if err != nil {
			r.warnOnce(reading.modelPath, reading.Identity.FileBase)
		}
		reading.Identity.GGUFSHA256 = sum
	}
	reading.modelPath = ""
	if r.Log != nil {
		r.Log.Debug("served identity read", "served_name", reading.Identity.ServedName, "file", reading.Identity.FileBase, "build", reading.Identity.Build)
	}
	return reading, nil
}

// warnOnce says, once for each file, that a model file could not be
// hashed. The reason is not logged: it would quote the path.
func (r *Reader) warnOnce(path, base string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warned[path] || r.Log == nil {
		return
	}
	if r.warned == nil {
		r.warned = map[string]bool{}
	}
	r.warned[path] = true
	r.Log.Warn("the model file could not be read, so its SHA-256 is left out of the served identity", "file", base)
}
