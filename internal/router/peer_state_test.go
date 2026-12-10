package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func newStatePeer(t *testing.T, peers map[string]http.HandlerFunc, models ...string) *Peer {
	t.Helper()
	cfg := config.Config{Peers: config.PeerDictionaryConfig{}}
	for peerID, handler := range peers {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		proxyURL, _ := url.Parse(server.URL)
		cfg.Peers[peerID] = config.PeerConfig{Proxy: server.URL, ProxyURL: proxyURL, Models: models}
	}
	pr, err := NewPeer(cfg, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

func TestPeer_ModelStates(t *testing.T) {
	var path string
	pr := newStatePeer(t, map[string]http.HandlerFunc{
		"kitchen": func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			w.Write([]byte(`{"data":[
				{"id":"a","status":{"value":"loaded"}},
				{"id":"b","status":{"value":"starting"},
				 "meta":{"llamaswap":{"loadingProgress":0.5,"loadingMessage":"loading tensors"}}},
				{"id":"c","status":{"value":"stopping"}},
				{"id":"d","status":{"value":"unloaded"},
				 "meta":{"llamaswap":{"loadingProgress":0.9}}},
				{"id":"e"},
				{"id":"not-configured","status":{"value":"loaded"}}
			]}`))
		},
	}, "a", "b", "c", "d", "e", "missing")

	states := pr.ModelStates(context.Background())

	if path != "/v1/models" {
		t.Errorf("fetched %q, want /v1/models", path)
	}
	want := map[string]string{
		"kitchen/a": "ready", "kitchen/b": "starting", "kitchen/c": "stopping", "kitchen/d": "stopped",
	}
	if len(states) != len(want) {
		t.Fatalf("states = %v, want only %v", states, want)
	}
	for fqn, state := range want {
		if states[fqn].State != state {
			t.Errorf("%s = %q, want %q", fqn, states[fqn].State, state)
		}
	}
	b := states["kitchen/b"]
	if b.LoadingProgress == nil || *b.LoadingProgress != 0.5 || b.LoadingMessage != "loading tensors" {
		t.Errorf("starting model lost its loading progress: %+v", b)
	}
	if states["kitchen/d"].LoadingProgress != nil {
		t.Error("loading progress kept for a model that is not starting")
	}
}

func TestPeer_ModelStates_PeerWithoutStatusIsNotAskedAgain(t *testing.T) {
	var calls atomic.Int32
	pr := newStatePeer(t, map[string]http.HandlerFunc{
		"provider": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Write([]byte(`{"data":[{"id":"a"},{"id":"b"}]}`))
		},
	}, "a")

	for range 3 {
		if states := pr.ModelStates(context.Background()); len(states) != 0 {
			t.Fatalf("states = %v, want none", states)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("peer was asked %d times, want 1", got)
	}
}

func TestPeer_ModelStates_UnreachablePeerLeavesModelsOut(t *testing.T) {
	var calls atomic.Int32
	pr := newStatePeer(t, map[string]http.HandlerFunc{
		"down": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		},
		"up": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"data":[{"id":"a","status":{"value":"loaded"}}]}`))
		},
	}, "a")

	for range 2 {
		states := pr.ModelStates(context.Background())
		if _, ok := states["down/a"]; ok {
			t.Error("state reported for a peer that failed")
		}
		if states["up/a"].State != "ready" {
			t.Errorf("up/a = %+v, want ready", states["up/a"])
		}
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("failing peer was asked %d times, want 2: a failure must not mark it stateless", got)
	}
}

func TestPeer_ModelStates_KnownProviderIsNotAsked(t *testing.T) {
	proxyURL, _ := url.Parse("https://openrouter.ai/api")
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"openrouter": {Proxy: proxyURL.String(), ProxyURL: proxyURL, Models: []string{"a"}},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	pr.members[0].transport.DialContext = nil
	pr.members[0].transport.Proxy = func(*http.Request) (*url.URL, error) {
		t.Error("a known API provider was asked for model states")
		return nil, http.ErrAbortHandler
	}

	if states := pr.ModelStates(context.Background()); len(states) != 0 {
		t.Errorf("states = %v, want none", states)
	}
}

func TestPeerModelState_Equal(t *testing.T) {
	half, alsoHalf, most := 0.5, 0.5, 0.9
	base := PeerModelState{State: "starting", LoadingProgress: &half, LoadingMessage: "m"}
	cases := []struct {
		name  string
		other PeerModelState
		want  bool
	}{
		{"same values", PeerModelState{State: "starting", LoadingProgress: &alsoHalf, LoadingMessage: "m"}, true},
		{"state", PeerModelState{State: "ready", LoadingProgress: &half, LoadingMessage: "m"}, false},
		{"message", PeerModelState{State: "starting", LoadingProgress: &half}, false},
		{"progress", PeerModelState{State: "starting", LoadingProgress: &most, LoadingMessage: "m"}, false},
		{"no progress", PeerModelState{State: "starting", LoadingMessage: "m"}, false},
	}
	for _, c := range cases {
		if got := base.Equal(c.other); got != c.want {
			t.Errorf("%s: Equal = %v, want %v", c.name, got, c.want)
		}
	}
}

// A llama-swap that only relays its own peers lists no status, but it is
// still a llama-swap and may gain local models.
func TestPeer_ModelStates_HubWithoutLocalModelsIsAskedAgain(t *testing.T) {
	var calls atomic.Int32
	pr := newStatePeer(t, map[string]http.HandlerFunc{
		"hub": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Write([]byte(`{"data":[{"id":"far/a","meta":{"llamaswap":{"type":"peer","peerID":"far"}}}]}`))
		},
	}, "far/a")

	for range 2 {
		pr.ModelStates(context.Background())
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("hub was asked %d times, want 2", got)
	}
}
