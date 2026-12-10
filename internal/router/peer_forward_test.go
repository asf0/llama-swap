package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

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

func TestPeer_LoadAndUnloadModel(t *testing.T) {
	var got []string
	pr := newForwardTestPeer(t, "peer-key", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("failed to load model"))
	})

	actions := map[string]func(http.ResponseWriter, *http.Request, string) bool{
		"load":   pr.LoadModel,
		"unload": pr.UnloadModel,
	}
	for _, name := range []string{"load", "unload"} {
		req := httptest.NewRequest(http.MethodPost, "/api/models/"+name+"/kitchen/org/qwen", nil)
		req.Header.Set("Authorization", "Bearer local-key")
		w := httptest.NewRecorder()
		if !actions[name](w, req, "kitchen/org/qwen") {
			t.Fatalf("%s reported the model is not a peer model", name)
		}
		// The peer's own answer is relayed, failures included.
		if w.Code != http.StatusBadGateway || w.Body.String() != "failed to load model" {
			t.Errorf("%s: response = %d %q", name, w.Code, w.Body.String())
		}
		if actions[name](httptest.NewRecorder(), req, "not-a-peer-model") {
			t.Errorf("%s claimed a model no peer serves", name)
		}
	}

	want := []string{
		"POST /base/api/models/load/org/qwen Bearer peer-key",
		"POST /base/api/models/unload/org/qwen Bearer peer-key",
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("peer saw %q, want %q", got, want)
	}
}

// A peer is normally configured with a bare host, and the request line must
// still carry an absolute path.
func TestPeer_Forward_ProxyURLWithoutPath(t *testing.T) {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
	}))
	defer server.Close()
	for _, suffix := range []string{"", "/"} {
		proxyURL, _ := url.Parse(server.URL + suffix)
		pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
			"kitchen": {Proxy: proxyURL.String(), ProxyURL: proxyURL, Models: []string{"qwen"}},
		}}, testLogger)
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		w := httptest.NewRecorder()
		pr.LogStream(w, httptest.NewRequest(http.MethodGet, "/logs/stream/kitchen/qwen", nil), "kitchen/qwen")
		pr.LoadModel(w, httptest.NewRequest(http.MethodPost, "/api/models/load/kitchen/qwen", nil), "kitchen/qwen")
		want := []string{"GET /logs/stream/qwen", "POST /api/models/load/qwen"}
		if w.Code != http.StatusOK || strings.Join(got, ", ") != strings.Join(want, ", ") {
			t.Errorf("proxy %q: status %d, peer saw %q, want %q", proxyURL, w.Code, got, want)
		}
	}
}

func TestPeerEndpoint(t *testing.T) {
	base, _ := url.Parse("http://peer:8080/base/")
	cases := []struct {
		modelID string
		want    string // escaped path; empty means rejected
	}{
		{"qwen", "/base/api/models/load/qwen"},
		{"org/qwen", "/base/api/models/load/org/qwen"},
		// Taken literally, not as an escape.
		{"50%off", "/base/api/models/load/50%25off"},
		{"a%2Fb", "/base/api/models/load/a%252Fb"},
		{"a b?c#d", "/base/api/models/load/a%20b%3Fc%23d"},
		{"../../api/models/unload", ""},
		{"a/./b", ""},
		{"a//b", ""},
		{"/a", ""},
		{"", ""},
	}
	for _, c := range cases {
		u, err := peerEndpoint(base, "api", "models", "load", c.modelID)
		if c.want == "" {
			if err == nil {
				t.Errorf("%q: accepted as %s", c.modelID, u)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.modelID, err)
			continue
		}
		if u.EscapedPath() != c.want {
			t.Errorf("%q: path = %s, want %s", c.modelID, u.EscapedPath(), c.want)
		}
	}
}

func TestPeer_Forward_RejectsModelIDThatLeavesItsEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("peer was reached at %s", r.URL.Path)
	}))
	defer server.Close()
	proxyURL, _ := url.Parse(server.URL)
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"kitchen": {Proxy: server.URL, ProxyURL: proxyURL, Models: []string{"../../api/models/unload"}},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/models/load/x", nil)
	if !pr.LoadModel(w, req, "kitchen/../../api/models/unload") {
		t.Fatal("configured model was not resolved")
	}
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestPeer_Forward_KnownProviderIsNotALlamaSwap(t *testing.T) {
	proxyURL, _ := url.Parse("https://openrouter.ai/api")
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"openrouter": {Proxy: proxyURL.String(), ProxyURL: proxyURL, Models: []string{"a"}},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range pr.members {
		m.relayTransport.DialContext = nil
		m.relayTransport.Proxy = func(*http.Request) (*url.URL, error) {
			t.Error("an API provider was sent a llama-swap request")
			return nil, http.ErrAbortHandler
		}
	}
	w := httptest.NewRecorder()
	if !pr.UnloadModel(w, httptest.NewRequest(http.MethodPost, "/api/models/unload/a", nil), "openrouter/a") {
		t.Fatal("configured model was not resolved")
	}
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

// A load answers only when the model is ready, which may take longer than
// the peer's response header timeout allows an inference request.
func TestPeer_Forward_NotBoundByResponseHeaderTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.Write([]byte("OK"))
	}))
	defer server.Close()
	proxyURL, _ := url.Parse(server.URL)
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"kitchen": {
			Proxy: server.URL, ProxyURL: proxyURL, Models: []string{"qwen"},
			Timeouts: config.TimeoutsConfig{ResponseHeader: 1},
		},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	pr.LoadModel(w, httptest.NewRequest(http.MethodPost, "/api/models/load/kitchen/qwen", nil), "kitchen/qwen")
	if w.Code != http.StatusOK {
		t.Errorf("status = %d %q, want 200", w.Code, w.Body.String())
	}
}
