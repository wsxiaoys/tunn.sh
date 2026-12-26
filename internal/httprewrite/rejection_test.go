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
