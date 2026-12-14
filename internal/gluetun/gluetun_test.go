package gluetun

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeGluetun is a control server holding a forwarded port.
type fakeGluetun struct {
	port int
	key  string // required X-API-Key, if any
}

func (f *fakeGluetun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.key != "" && r.Header.Get("X-API-Key") != f.key {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method+" "+r.URL.Path != "GET /v1/portforward" {
		http.NotFound(w, r)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"port": f.port, "ports": []int{f.port}})
}

func TestForwardedPort(t *testing.T) {
	f := &fakeGluetun{port: 40000, key: "k"}
	srv := httptest.NewServer(f)
	defer srv.Close()

	if p, err := New(srv.URL, "k").ForwardedPort(context.Background()); err != nil || p != 40000 {
		t.Fatalf("got %d, %v; want 40000", p, err)
	}
	_, err := New(srv.URL, "wrong").ForwardedPort(context.Background())
	if err == nil || !strings.Contains(err.Error(), "GET /v1/portforward") {
		t.Fatalf("a refused key should name the route to allow, got %v", err)
	}
}

func TestDetect(t *testing.T) {
	open := httptest.NewServer(&fakeGluetun{})
	defer open.Close()
	locked := httptest.NewServer(&fakeGluetun{key: "k"})
	defer locked.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html>not gluetun</html>"))
	}))
	defer other.Close()

	ctx := context.Background()
	if got := Detect(ctx, []string{"http://127.0.0.1:1", other.URL, open.URL}); got != open.URL {
		t.Fatalf("got %q, want the gluetun server", got)
	}
	if got := Detect(ctx, []string{locked.URL, open.URL}); got != locked.URL {
		t.Fatalf("gluetun asking for a key still counts and comes first; got %q", got)
	}
	if got := Detect(ctx, []string{other.URL}); got != "" {
		t.Fatalf("got %q, want none", got)
	}
}
