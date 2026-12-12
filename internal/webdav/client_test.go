package webdav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientAuthAndPathEscaping(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "alice" || p != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		gotPath = r.URL.Path
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:propstat><d:prop><d:getetag>"abc-1"</d:getetag><d:getcontentlength>5</d:getcontentlength></d:prop></d:propstat></d:response></d:multistatus>`))
		case http.MethodHead:
			w.Header().Set("ETag", `"abc-1"`)
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			w.Header().Set("ETag", `"abc-1"`)
			_, _ = w.Write([]byte("hello"))
		case http.MethodPut:
			if im := r.Header.Get("If-Match"); im != "" && im != `"abc-1"` {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("ETag", `"abc-2"`)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	cl, err := NewClient(srv.URL, "alice", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := cl.CheckConnection(ctx); err != nil {
		t.Fatalf("CheckConnection failed: %v", err)
	}

	remotePath := "/моя папка/my db.kdbx"
	meta, err := cl.Stat(ctx, remotePath)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if !meta.Exists || meta.ETag != `"abc-1"` || meta.Size != 5 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if gotPath != remotePath {
		t.Fatalf("path mismatch: got %q want %q", gotPath, remotePath)
	}

	var buf bytes.Buffer
	dlMeta, err := cl.Download(ctx, remotePath, &buf)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if buf.String() != "hello" || dlMeta.ETag != `"abc-1"` {
		t.Fatalf("unexpected download: %q %+v", buf.String(), dlMeta)
	}

	upMeta, err := cl.Upload(ctx, remotePath, bytes.NewReader([]byte("world!")), 6, `"abc-1"`)
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if upMeta.ETag != `"abc-2"` {
		t.Fatalf("unexpected upload meta: %+v", upMeta)
	}

	// Wrong If-Match -> 412
	_, err = cl.Upload(ctx, remotePath, bytes.NewReader([]byte("x")), 1, `"stale"`)
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed, got %v", err)
	}

	// Bad credentials -> ErrUnauthorized
	badCl, _ := NewClient(srv.URL, "alice", "wrong", false)
	if err := badCl.CheckConnection(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
}

func TestStatPropfindFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:propstat>
      <D:prop>
        <D:getetag>"pf-42"</D:getetag>
        <D:getlastmodified>Sat, 12 Dec 2026 10:00:00 GMT</D:getlastmodified>
        <D:getcontentlength>123</D:getcontentlength>
      </D:prop>
    </D:propstat>
  </D:response>
</D:multistatus>`))
		}
	}))
	defer srv.Close()

	cl, err := NewClient(srv.URL, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := cl.Stat(context.Background(), "/db.kdbx")
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if !meta.Exists || meta.ETag != `"pf-42"` || meta.Size != 123 {
		t.Fatalf("unexpected PROPFIND meta: %+v", meta)
	}
}
