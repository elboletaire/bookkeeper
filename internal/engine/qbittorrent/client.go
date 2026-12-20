// Package qbittorrent drives an existing qBittorrent over its WebUI API v2.
package qbittorrent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/elboletaire/bookkeeper/internal/engine"
)

// ErrUnauthorized: the WebUI refused the credentials, or there are none to retry with.
var ErrUnauthorized = errors.New("qbittorrent: unauthorized")

// Info is one entry of torrents/info, with the fields we use.
type Info struct {
	Hash       string  `json:"hash"` // torrent ID, used for delete
	InfoHashV1 string  `json:"infohash_v1"`
	Name       string  `json:"name"`
	Category   string  `json:"category"`
	State      string  `json:"state"`
	Progress   float64 `json:"progress"`
	TotalSize  int64   `json:"total_size"` // <=0 until metadata is known
	AddedOn    int64   `json:"added_on"`
}

// BTIH returns the lowercase v1 infohash, falling back to the torrent ID for v2-only torrents.
func (i Info) BTIH() string {
	if i.InfoHashV1 != "" {
		return strings.ToLower(i.InfoHashV1)
	}
	return strings.ToLower(i.Hash)
}

// Client is a minimal WebUI API v2 client. It logs in again once when a call is refused.
type Client struct {
	baseURL  string
	username string
	password string
	http     *http.Client
}

// request is kept as bytes so it can be sent again after a re-login.
type request struct {
	method      string
	path        string
	contentType string
	body        []byte
}

func NewClient(baseURL, username, password string) *Client {
	jar, _ := cookiejar.New(nil) // New(nil) never fails
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
		http:     &http.Client{Jar: jar, Timeout: 30 * time.Second},
	}
}

func (c *Client) Login(ctx context.Context) error {
	r := formRequest(http.MethodPost, "auth/login", url.Values{
		"username": {c.username},
		"password": {c.password},
	})
	status, body, err := c.roundTrip(ctx, r)
	if err != nil {
		return err
	}
	// qBittorrent 5.x answers 401 on bad credentials; older versions answer 200 "Fails.".
	if status == http.StatusUnauthorized || status == http.StatusForbidden || strings.TrimSpace(string(body)) == "Fails." {
		return ErrUnauthorized
	}
	return statusErr(r, status, body)
}

func (c *Client) Version(ctx context.Context) (string, error) {
	r := request{method: http.MethodGet, path: "app/version"}
	status, body, err := c.do(ctx, r)
	if err != nil {
		return "", err
	}
	if err := statusErr(r, status, body); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(body)), nil
}

func (c *Client) List(ctx context.Context, category string) ([]Info, error) {
	r := request{method: http.MethodGet, path: "torrents/info?" + url.Values{"category": {category}}.Encode()}
	status, body, err := c.do(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := statusErr(r, status, body); err != nil {
		return nil, err
	}
	var infos []Info
	if err := json.Unmarshal(body, &infos); err != nil {
		return nil, fmt.Errorf("qbittorrent: decode torrents/info: %w", err)
	}
	return infos, nil
}

// Add sends the magnet to torrents/add. Empty savePath, category or tags are omitted.
func (c *Client) Add(ctx context.Context, magnet, savePath, category, tags string) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fields := [][2]string{{"savepath", savePath}, {"category", category}, {"tags", tags}}
	if err := mw.WriteField("urls", magnet); err != nil {
		return fmt.Errorf("qbittorrent: write multipart field urls: %w", err)
	}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return fmt.Errorf("qbittorrent: write multipart field %s: %w", f[0], err)
		}
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("qbittorrent: close multipart: %w", err)
	}
	r := request{method: http.MethodPost, path: "torrents/add", contentType: mw.FormDataContentType(), body: buf.Bytes()}
	status, body, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	// Older WebUIs answer 200 "Fails." for a refused add; 409 and 415 are the 5.x refusals.
	if status == http.StatusConflict || status == http.StatusUnsupportedMediaType || strings.TrimSpace(string(body)) == "Fails." {
		return engine.ErrRejected
	}
	return statusErr(r, status, body)
}

// Delete removes torrents by ID. It sends nothing when hashes is empty.
// "all" would make the WebUI delete every torrent, so it is refused with the empty and "|" cases.
func (c *Client) Delete(ctx context.Context, hashes []string, deleteFiles bool) error {
	if len(hashes) == 0 {
		return nil
	}
	for _, h := range hashes {
		if h == "" || strings.Contains(h, "|") || strings.EqualFold(h, "all") {
			return fmt.Errorf("qbittorrent: refusing to delete invalid torrent ID %q", h)
		}
	}
	r := formRequest(http.MethodPost, "torrents/delete", url.Values{
		"hashes":      {strings.Join(hashes, "|")},
		"deleteFiles": {fmt.Sprint(deleteFiles)},
	})
	status, body, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	return statusErr(r, status, body)
}

// EnsureCategory creates the category; an existing one answers 409, which is fine.
func (c *Client) EnsureCategory(ctx context.Context, name string) error {
	r := formRequest(http.MethodPost, "torrents/createCategory", url.Values{"category": {name}})
	status, body, err := c.do(ctx, r)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		return nil
	}
	return statusErr(r, status, body)
}

// do sends r and, on 401 or 403, logs in and retries once when a password is set.
func (c *Client) do(ctx context.Context, r request) (int, []byte, error) {
	status, body, err := c.roundTrip(ctx, r)
	if err != nil || !isAuthFailure(status) {
		return status, body, err
	}
	if c.password == "" {
		return 0, nil, ErrUnauthorized
	}
	if err := c.Login(ctx); err != nil {
		return 0, nil, err
	}
	status, body, err = c.roundTrip(ctx, r)
	if err == nil && isAuthFailure(status) {
		return 0, nil, fmt.Errorf("%w (check credentials, WebUI host header validation or IP ban)", ErrUnauthorized)
	}
	return status, body, err
}

func (c *Client) roundTrip(ctx context.Context, r request) (int, []byte, error) {
	var reqBody io.Reader
	if r.body != nil {
		reqBody = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.baseURL+"/api/v2/"+r.path, reqBody)
	if err != nil {
		return 0, nil, fmt.Errorf("qbittorrent: build %s %s: %w", r.method, r.path, err)
	}
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("qbittorrent: %s %s: %w", r.method, r.path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("qbittorrent: read %s %s: %w", r.method, r.path, err)
	}
	return resp.StatusCode, body, nil
}

func formRequest(method, path string, values url.Values) request {
	return request{
		method:      method,
		path:        path,
		contentType: "application/x-www-form-urlencoded",
		body:        []byte(values.Encode()),
	}
}

func isAuthFailure(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// statusErr returns nil for 2xx and an error carrying the status and the start of the body otherwise.
func statusErr(r request, status int, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	const maxBody = 200
	snippet := body
	if len(snippet) > maxBody {
		snippet = snippet[:maxBody]
	}
	return fmt.Errorf("qbittorrent: %s %s: status %d: %s", r.method, r.path, status, snippet)
}
