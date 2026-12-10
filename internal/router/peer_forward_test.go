package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// newForwardTestPeer returns a Peer with one peer, "kitchen", that serves
// model "org/qwen" from handler and authenticates with apiKey.
func newForwardTestPeer(t *testing.T, apiKey string, handler http.HandlerFunc) *Peer {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	proxyURL, err := url.Parse(server.URL + "/base")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"kitchen": {
			Proxy:    proxyURL.String(),
			ProxyURL: proxyURL,
			ApiKey:   apiKey,
			Models:   []string{"org/qwen"},
		},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

func TestPeer_LogStream(t *testing.T) {
	var got *http.Request
	pr := newForwardTestPeer(t, "peer-key", func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Write([]byte("peer log line\n"))
	})

	req := httptest.NewRequest(http.MethodGet, "/logs/stream/kitchen/org/qwen?no-history", nil)
	req.Header.Set("Authorization", "Bearer local-key")
	req.Header.Set("Cookie", "session=local")
	req.Header.Set("Origin", "http://localhost:8080")
	w := httptest.NewRecorder()

	if !pr.LogStream(w, req, "kitchen/org/qwen") {
		t.Fatal("LogStream reported the model is not a peer model")
	}
	if w.Code != http.StatusOK || w.Body.String() != "peer log line\n" {
		t.Fatalf("response = %d %q", w.Code, w.Body.String())
	}
	if got.URL.Path != "/base/logs/stream/org/qwen" {
		t.Errorf("peer path = %q, want /base/logs/stream/org/qwen", got.URL.Path)
	}
	if got.URL.RawQuery != "no-history" {
		t.Errorf("peer query = %q, want no-history", got.URL.RawQuery)
	}
	if auth := got.Header.Get("Authorization"); auth != "Bearer peer-key" {
		t.Errorf("Authorization = %q, want the peer's key", auth)
	}
	if got.Header.Get("Cookie") != "" || got.Header.Get("Origin") != "" {
		t.Errorf("caller's Cookie or Origin reached the peer: %v", got.Header)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("peer's CORS header was relayed")
	}
}

func TestPeer_LogStream_CallerCredentialsStayLocal(t *testing.T) {
	var got http.Header
	pr := newForwardTestPeer(t, "", func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	})

	req := httptest.NewRequest(http.MethodGet, "/logs/stream/kitchen/org/qwen", nil)
	req.Header.Set("Authorization", "Bearer local-key")
	req.Header.Set("x-api-key", "local-key")
	pr.LogStream(httptest.NewRecorder(), req, "kitchen/org/qwen")

	if got.Get("Authorization") != "" || got.Get("x-api-key") != "" {
		t.Errorf("caller's credentials reached a peer with no apiKey: %v", got)
	}
}

func TestPeer_LogStream_NotAPeerModel(t *testing.T) {
	pr := newForwardTestPeer(t, "", func(w http.ResponseWriter, r *http.Request) {
		t.Error("peer was contacted for a model it does not serve")
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/logs/stream/other", nil)
	if pr.LogStream(w, req, "other") {
		t.Error("LogStream claimed a model no peer serves")
	}
}
