package httprewrite

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSniffHostRejectionRestoresBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gpu.tunn:5173/app?tab=1", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")

	payload := "Blocked request. This host (\"gpu.tunn\") is not allowed. To allow this host, add it to server.allowedHosts."
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(payload)),
	}

	hr, matched := SniffHostRejection(req, resp, "gpu.tunn", "5173")
	if !matched {
		t.Fatalf("SniffHostRejection matched = false, want true")
	}
	if hr.Origin != "gpu.tunn:5173" {
		t.Errorf("Origin = %q, want gpu.tunn:5173", hr.Origin)
	}
	if hr.URL != "http://gpu.tunn:5173/app?tab=1" {
		t.Errorf("URL = %q, want http://gpu.tunn:5173/app?tab=1", hr.URL)
	}
	if hr.Status != http.StatusForbidden {
		t.Errorf("Status = %d, want 403", hr.Status)
	}
	if !strings.Contains(hr.Snippet, "Blocked request.") {
		t.Errorf("Snippet = %q, want Vite rejection text", hr.Snippet)
	}
	gotBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(gotBody) != payload {
		t.Fatalf("restored body = %q, want %q", string(gotBody), payload)
	}
}

func TestSniffHostRejectionNonMatchPreservesBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://gpu.tunn:5173/", nil)
	req.Header.Set("Accept", "text/html")
	payload := "Forbidden: invalid session cookie"
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"text/plain"}},
		Body:       io.NopCloser(strings.NewReader(payload)),
	}
	if _, matched := SniffHostRejection(req, resp, "gpu.tunn", "5173"); matched {
		t.Fatalf("SniffHostRejection matched generic auth 403, want false")
	}
	gotBody, _ := io.ReadAll(resp.Body)
	if string(gotBody) != payload {
		t.Fatalf("restored body = %q, want %q", string(gotBody), payload)
	}
}

func TestSniffHostRejectionMatrix(t *testing.T) {
	t.Parallel()

	tail := strings.Repeat("x", hostRejectionSniffLimit+2000)
	for _, tc := range []struct {
		name string
		st   int
		ct   string
		body string
	}{
		{"vite_large_body", http.StatusForbidden, "text/plain", `Blocked request. This host ("laptop.tunn") is not allowed. To allow this host, add "laptop.tunn" to server.allowedHosts.` + tail},
		{"webpack", http.StatusBadRequest, "text/plain", "Invalid Host header"},
		{"django", http.StatusBadRequest, "text/html", "<h1>DisallowedHost at /</h1><p>Invalid HTTP_HOST header: 'laptop.tunn'.</p>"},
		{"rails", http.StatusForbidden, "text/html", "<h1>Blocked hosts: laptop.tunn</h1>"},
		{"generic", http.StatusMisdirectedRequest, "text/plain", "Host header is not allowed"},
	} {
		t.Run("positive_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://laptop.tunn:5173/app?q=1", nil)
			req.Header.Set("Sec-Fetch-Dest", "document")
			resp := &http.Response{
				StatusCode: tc.st,
				Header:     http.Header{"Content-Type": []string{tc.ct}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			hr, ok := SniffHostRejection(req, resp, "laptop.tunn", "5173")
			if !ok {
				t.Fatalf("SniffHostRejection matched = false, want true")
			}
			if hr.Origin != "laptop.tunn:5173" || hr.URL != "http://laptop.tunn:5173/app?q=1" || hr.Status != tc.st {
				t.Fatalf("HostRejection = %+v", hr)
			}
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(gotBody) != tc.body {
				t.Fatalf("restored body len = %d, want %d", len(gotBody), len(tc.body))
			}
		})
	}

	t.Run("positive_accept_html_without_sec_fetch", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://laptop.tunn:5173/", nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
		resp := &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader(`Blocked request. This host ("laptop.tunn") is not allowed.`)),
		}
		if _, ok := SniffHostRejection(req, resp, "laptop.tunn", "5173"); !ok {
			t.Fatal("expected match for plain Accept: text/html navigation")
		}
	})

	for _, tc := range []struct {
		name   string
		method string
		reqHdr http.Header
		st     int
		ct     string
		ce     string
		body   string
	}{
		{"post_method", http.MethodPost, http.Header{"Sec-Fetch-Dest": {"document"}}, http.StatusForbidden, "text/plain", "", "Invalid Host header"},
		{"subresource_sec_fetch_dest", http.MethodGet, http.Header{"Sec-Fetch-Dest": {"empty"}, "Accept": {"text/html"}}, http.StatusForbidden, "text/plain", "", "Invalid Host header"},
		{"cors_sec_fetch_mode", http.MethodGet, http.Header{"Sec-Fetch-Mode": {"cors"}, "Accept": {"text/html"}}, http.StatusForbidden, "text/plain", "", "Invalid Host header"},
		{"gzip_encoding", http.MethodGet, http.Header{"Sec-Fetch-Dest": {"document"}}, http.StatusForbidden, "text/plain", "gzip", "Invalid Host header"},
		{"json_content_type", http.MethodGet, http.Header{"Sec-Fetch-Dest": {"document"}}, http.StatusForbidden, "application/json", "", `{"error":"Invalid Host header"}`},
		{"status_404", http.MethodGet, http.Header{"Sec-Fetch-Dest": {"document"}}, http.StatusNotFound, "text/plain", "", "Invalid Host header"},
	} {
		t.Run("negative_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://laptop.tunn:5173/", nil)
			req.Header = tc.reqHdr
			respHdr := http.Header{"Content-Type": []string{tc.ct}}
			if tc.ce != "" {
				respHdr.Set("Content-Encoding", tc.ce)
			}
			resp := &http.Response{
				StatusCode: tc.st,
				Header:     respHdr,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			if _, ok := SniffHostRejection(req, resp, "laptop.tunn", "5173"); ok {
				t.Fatalf("SniffHostRejection unexpectedly matched %s", tc.name)
			}
		})
	}
}
