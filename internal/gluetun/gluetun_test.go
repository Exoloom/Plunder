package gluetun

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeGluetun is a control server holding a forwarded port and the VPN status changes it received.
type fakeGluetun struct {
	mu      sync.Mutex
	port    int
	key     string // required X-API-Key, if any
	changes []string
}

func (f *fakeGluetun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.key != "" && r.Header.Get("X-API-Key") != f.key {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/portforward":
		json.NewEncoder(w).Encode(map[string]any{"port": f.port, "ports": []int{f.port}})
	case "PUT /v1/vpn/status":
		var body struct{ Status string }
		json.NewDecoder(r.Body).Decode(&body)
		f.changes = append(f.changes, body.Status)
		if body.Status == "running" {
			f.port = 51820
		}
		json.NewEncoder(w).Encode(map[string]string{"outcome": body.Status})
	default:
		http.NotFound(w, r)
	}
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

func TestReconnectStopsThenStarts(t *testing.T) {
	f := &fakeGluetun{key: "k"}
	srv := httptest.NewServer(f)
	defer srv.Close()

	c := New(srv.URL, "k")
	if err := c.Reconnect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.changes, ","); got != "stopped,running" {
		t.Fatalf("status changes %q, want stopped,running", got)
	}
	if p, _ := c.ForwardedPort(context.Background()); p != 51820 {
		t.Fatalf("port after reconnect %d, want 51820", p)
	}

	err := New(srv.URL, "").Reconnect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "PUT /v1/vpn/status") {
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
