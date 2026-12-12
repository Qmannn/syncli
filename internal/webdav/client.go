package webdav

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	ErrUnauthorized       = errors.New("webdav authentication failed")
	ErrNotFound           = errors.New("remote file not found")
	ErrPreconditionFailed = errors.New("remote file modified concurrently (412)")
)

type RemoteMeta struct {
	Exists       bool
	ETag         string // exact ETag header value (used for If-Match)
	LastModified string
	Size         int64
}

// Fingerprint returns a stable change token for the remote file.
// Prefers ETag, falls back to Last-Modified + Content-Length.
func (m RemoteMeta) Fingerprint() string {
	if m.ETag != "" {
		return "etag:" + m.ETag
	}
	if m.LastModified != "" || m.Size > 0 {
		return fmt.Sprintf("lm:%s;sz:%d", m.LastModified, m.Size)
	}
	return ""
}

type Client struct {
	baseURL  *url.URL
	username string
	password string
	http     *http.Client
}

func NewClient(rawURL, username, password string, insecureTLS bool) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("parse webdav url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported url scheme %q", u.Scheme)
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: insecureTLS, //nolint:gosec // user-controlled option for self-signed NAS certs
		},
	}

	return &Client{
		baseURL:  u,
		username: username,
		password: password,
		http: &http.Client{
			Transport: transport,
		},
	}, nil
}

func (c *Client) resolveURL(remotePath string) string {
	u := *c.baseURL
	basePath := strings.TrimRight(u.Path, "/")
	cleanRemote := "/" + strings.TrimLeft(strings.TrimSpace(remotePath), "/")
	full := basePath + cleanRemote

	segments := strings.Split(full, "/")
	escaped := make([]string, len(segments))
	for i, seg := range segments {
		escaped[i] = url.PathEscape(seg)
	}
	u.Path = full
	u.RawPath = strings.Join(escaped, "/")
	return u.String()
}

func (c *Client) newRequest(ctx context.Context, method, remotePath string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.resolveURL(remotePath), body)
	if err != nil {
		return nil, err
	}
	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	req.Header.Set("User-Agent", "syncli/1.0")
	return req, nil
}

// CheckConnection verifies connectivity and credentials against the base WebDAV URL.
func (c *Client) CheckConnection(ctx context.Context) error {
	req, err := c.newRequest(ctx, "PROPFIND", "/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Depth", "0")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	// Some servers reject PROPFIND on root; try OPTIONS as fallback.
	req2, err := c.newRequest(ctx, http.MethodOptions, "/", nil)
	if err != nil {
		return err
	}
	resp2, err := c.http.Do(req2)
	if err != nil {
		return err
	}
	defer resp2.Body.Close()
	_, _ = io.Copy(io.Discard, resp2.Body)

	if resp2.StatusCode == http.StatusUnauthorized || resp2.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp2.StatusCode)
	}
	if resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("unexpected HTTP status %d from WebDAV server", resp2.StatusCode)
}

// Stat returns metadata for remotePath. Uses HEAD first and falls back to PROPFIND if needed.
func (c *Client) Stat(ctx context.Context, remotePath string) (RemoteMeta, error) {
	req, err := c.newRequest(ctx, http.MethodHead, remotePath, nil)
	if err != nil {
		return RemoteMeta{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return RemoteMeta{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	switch resp.StatusCode {
	case http.StatusOK:
		meta := metaFromHeaders(resp.Header)
		if meta.Fingerprint() != "" {
			return meta, nil
		}
		// Fall back to PROPFIND if HEAD returned neither ETag nor Last-Modified.
		return c.propfindStat(ctx, remotePath)
	case http.StatusNotFound:
		return RemoteMeta{Exists: false}, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return RemoteMeta{}, fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	case http.StatusMethodNotAllowed:
		return c.propfindStat(ctx, remotePath)
	default:
		return RemoteMeta{}, fmt.Errorf("webdav HEAD %s: HTTP %d", remotePath, resp.StatusCode)
	}
}

func (c *Client) propfindStat(ctx context.Context, remotePath string) (RemoteMeta, error) {
	const body = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:">
  <d:prop>
    <d:getetag/>
    <d:getlastmodified/>
    <d:getcontentlength/>
  </d:prop>
</d:propfind>`

	req, err := c.newRequest(ctx, "PROPFIND", remotePath, strings.NewReader(body))
	if err != nil {
		return RemoteMeta{}, err
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")

	resp, err := c.http.Do(req)
	if err != nil {
		return RemoteMeta{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, resp.Body)
		return RemoteMeta{Exists: false}, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, resp.Body)
		return RemoteMeta{}, fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	case http.StatusMultiStatus, http.StatusOK:
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return RemoteMeta{}, fmt.Errorf("read PROPFIND response: %w", err)
		}
		return parsePropfind(raw)
	default:
		_, _ = io.Copy(io.Discard, resp.Body)
		return RemoteMeta{}, fmt.Errorf("webdav PROPFIND %s: HTTP %d", remotePath, resp.StatusCode)
	}
}

func parsePropfind(raw []byte) (RemoteMeta, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	meta := RemoteMeta{Exists: true}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return RemoteMeta{}, fmt.Errorf("parse PROPFIND XML: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch strings.ToLower(se.Name.Local) {
		case "getetag":
			var v string
			if err := dec.DecodeElement(&v, &se); err == nil && meta.ETag == "" {
				meta.ETag = strings.TrimSpace(v)
			}
		case "getlastmodified":
			var v string
			if err := dec.DecodeElement(&v, &se); err == nil && meta.LastModified == "" {
				meta.LastModified = strings.TrimSpace(v)
			}
		case "getcontentlength":
			var v string
			if err := dec.DecodeElement(&v, &se); err == nil && meta.Size == 0 {
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
					meta.Size = n
				}
			}
		}
	}
	return meta, nil
}

// Download streams remotePath into w and returns the remote metadata.
func (c *Client) Download(ctx context.Context, remotePath string, w io.Writer) (RemoteMeta, error) {
	req, err := c.newRequest(ctx, http.MethodGet, remotePath, nil)
	if err != nil {
		return RemoteMeta{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return RemoteMeta{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		n, err := io.Copy(w, resp.Body)
		if err != nil {
			return RemoteMeta{}, fmt.Errorf("download %s: %w", remotePath, err)
		}
		meta := metaFromHeaders(resp.Header)
		if meta.Size == 0 {
			meta.Size = n
		}
		if meta.Fingerprint() == "" {
			if statMeta, err := c.Stat(ctx, remotePath); err == nil && statMeta.Exists {
				meta = statMeta
			}
		}
		return meta, nil
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, resp.Body)
		return RemoteMeta{Exists: false}, ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, resp.Body)
		return RemoteMeta{}, fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	default:
		_, _ = io.Copy(io.Discard, resp.Body)
		return RemoteMeta{}, fmt.Errorf("webdav GET %s: HTTP %d", remotePath, resp.StatusCode)
	}
}

// Upload writes r (with exact byte length size) to remotePath.
// If ifMatchETag is non-empty, sets If-Match for optimistic concurrency control.
func (c *Client) Upload(ctx context.Context, remotePath string, r io.Reader, size int64, ifMatchETag string) (RemoteMeta, error) {
	req, err := c.newRequest(ctx, http.MethodPut, remotePath, r)
	if err != nil {
		return RemoteMeta{}, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	if ifMatchETag != "" {
		req.Header.Set("If-Match", ifMatchETag)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return RemoteMeta{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		meta := metaFromHeaders(resp.Header)
		// Apache/Synology mod_dav often omits ETag on PUT responses; refresh via Stat.
		if meta.ETag == "" {
			if statMeta, err := c.Stat(ctx, remotePath); err == nil && statMeta.Exists {
				return statMeta, nil
			}
		}
		if meta.Size == 0 {
			meta.Size = size
		}
		return meta, nil
	case http.StatusPreconditionFailed:
		return RemoteMeta{}, ErrPreconditionFailed
	case http.StatusUnauthorized, http.StatusForbidden:
		return RemoteMeta{}, fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	default:
		return RemoteMeta{}, fmt.Errorf("webdav PUT %s: HTTP %d", remotePath, resp.StatusCode)
	}
}

func metaFromHeaders(h http.Header) RemoteMeta {
	meta := RemoteMeta{
		Exists:       true,
		ETag:         strings.TrimSpace(h.Get("ETag")),
		LastModified: strings.TrimSpace(h.Get("Last-Modified")),
	}
	if cl := strings.TrimSpace(h.Get("Content-Length")); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil {
			meta.Size = n
		}
	}
	return meta
}

// IsNetworkError returns true if err looks like a transient connectivity/timeout issue.
func IsNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		// Unwrap url.Error unless it's a TLS certificate verification failure?
		// Still offline/unreachable if dial/EOF/reset.
		if errors.Is(urlErr.Err, io.EOF) || errors.Is(urlErr.Err, io.ErrUnexpectedEOF) {
			return true
		}
		return IsNetworkError(urlErr.Err)
	}
	return false
}
