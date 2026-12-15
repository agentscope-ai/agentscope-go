package workspace

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A current lifecycle server rejects the legacy API-key header; file bytes
// come from the discovered execd endpoint, not from lifecycle JSON.
func TestOpenSandboxCurrentProtocol(t *testing.T) {
	data := []byte{0, 255, 'Y', 'Q', '=', '='}
	execd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-EXECD-ACCESS-TOKEN") != "route-token" {
			t.Error("missing endpoint header")
		}
		if r.Header.Get("OPEN-SANDBOX-API-KEY") != "" {
			t.Error("lifecycle credential leaked to execd")
		}
		if r.URL.Path != "/files/download" || r.URL.Query().Get("path") != "/home/user/a &?#.bin" {
			t.Errorf("unexpected execd request: %s", r.URL)
		}
		_, _ = w.Write(data)
	}))
	defer execd.Close()
	lifecycle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("OPEN-SANDBOX-API-KEY") != "key" {
			http.Error(w, "wrong auth", 401)
			return
		}
		if r.URL.Path != "/v1/sandboxes/sb/endpoints/44772" {
			t.Errorf("unexpected lifecycle request: %s", r.URL)
		}
		_, _ = fmt.Fprintf(w, `{"endpoint":%q,"headers":{"X-EXECD-ACCESS-TOKEN":"route-token"}}`, execd.URL)
	}))
	defer lifecycle.Close()
	ws, err := NewOpenSandboxWorkspace(OpenSandboxConfig{BaseURL: lifecycle.URL + "/v1", APIKey: "key", SandboxID: "sb"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ws.ReadFile(context.Background(), "/home/user/a &?#.bin")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("binary content changed: %q", got)
	}
}
