package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

func newPeerStateTestServer(t *testing.T, states func() map[string]router.PeerModelState) *Server {
	t.Helper()
	peer := newStubRouter(nil, "")
	peer.modelStates = states
	s := newTestServerWithConfig(config.Config{
		Peers: config.PeerDictionaryConfig{"kitchen": {Models: []string{"qwen"}}},
	}, newStubRouter(nil, ""), peer)
	t.Cleanup(s.shutdownFn)
	return s
}

func peerModelInFeed(t *testing.T, s *Server, id string) apiModel {
	t.Helper()
	for _, m := range s.modelStatus() {
		if m.Id == id {
			return m
		}
	}
	t.Fatalf("%s not in the model feed", id)
	return apiModel{}
}

func TestServer_PeerStates_PolledOnlyWhileWatched(t *testing.T) {
	var calls atomic.Int32
	s := newPeerStateTestServer(t, func() map[string]router.PeerModelState {
		calls.Add(1)
		return map[string]router.PeerModelState{"kitchen/qwen": {State: "ready"}}
	})

	if m := peerModelInFeed(t, s, "kitchen/qwen"); m.State != "" {
		t.Fatalf("state = %q before anyone watched, want none", m.State)
	}
	if calls.Load() != 0 {
		t.Fatal("peers were polled with no watcher")
	}

	changed := make(chan struct{}, 4)
	defer event.On(func(swaputil.PeerStateChangedEvent) { changed <- struct{}{} })()

	first := s.watchPeerStates()
	second := s.watchPeerStates()
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("no PeerStateChangedEvent after the first round")
	}
	if m := peerModelInFeed(t, s, "kitchen/qwen"); m.State != "ready" || m.PeerID != "kitchen" {
		t.Errorf("feed entry = %+v, want state ready", m)
	}

	first()
	first() // releasing twice must not count twice
	if _, ok := s.peerModelState("kitchen/qwen"); !ok {
		t.Error("state dropped while a client is still watching")
	}

	second()
	if _, ok := s.peerModelState("kitchen/qwen"); ok {
		t.Error("state kept after the last watcher left")
	}
	seen := calls.Load()
	s.refreshPeerStates()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != seen {
		t.Error("peers were polled after the last watcher left")
	}
}

func TestServer_PeerStates_RefreshRunsARoundNow(t *testing.T) {
	var mu sync.Mutex
	state := "stopped"
	s := newPeerStateTestServer(t, func() map[string]router.PeerModelState {
		mu.Lock()
		defer mu.Unlock()
		return map[string]router.PeerModelState{"kitchen/qwen": {State: state}}
	})

	changed := make(chan struct{}, 4)
	defer event.On(func(swaputil.PeerStateChangedEvent) { changed <- struct{}{} })()
	defer s.watchPeerStates()()

	wait := func(want string) {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(2 * time.Second):
			t.Fatalf("no change event while waiting for %q", want)
		}
		if got, _ := s.peerModelState("kitchen/qwen"); got.State != want {
			t.Fatalf("state = %q, want %q", got.State, want)
		}
	}
	wait("stopped")

	mu.Lock()
	state = "starting"
	mu.Unlock()
	s.refreshPeerStates()
	wait("starting")
}

func TestServer_PeerStates_NoPeersNoPolling(t *testing.T) {
	peer := newStubRouter(nil, "")
	peer.modelStates = func() map[string]router.PeerModelState {
		t.Error("polled with no peers configured")
		return nil
	}
	s := newTestServer(newStubRouter(nil, ""), peer)
	release := s.watchPeerStates()
	time.Sleep(20 * time.Millisecond)
	release()
}

func newPeerActionTestServer(t *testing.T) (*Server, *stubRouter, *[]string) {
	t.Helper()
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  local:
    proxy: http://127.0.0.1:9999
peers:
  kitchen:
    proxy: http://kitchen.invalid
    models: [org/qwen]
`))
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	peer := newStubRouter(nil, "")
	peer.peerAction = func(action string, w http.ResponseWriter, r *http.Request, model string) bool {
		calls = append(calls, action+" "+model)
		w.Write([]byte("peer says OK"))
		return true
	}
	local := newStubRouter([]string{"local"}, "")
	s := newTestServerWithConfig(cfg, local, peer)
	t.Cleanup(s.shutdownFn)
	return s, local, &calls
}

func TestServer_PeerModelLoadAndUnload(t *testing.T) {
	s, local, calls := newPeerActionTestServer(t)

	for _, path := range []string{
		"/api/models/load/kitchen/org/qwen",
		"/api/models/load/kitchen%2Forg%2Fqwen",
		"/api/models/unload/kitchen/org/qwen",
		// The bare name resolves to the one peer that serves it.
		"/api/models/unload/org/qwen",
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != http.StatusOK || w.Body.String() != "peer says OK" {
			t.Errorf("%s: response = %d %q, want the peer's answer", path, w.Code, w.Body.String())
		}
	}
	want := []string{"load kitchen/org/qwen", "load kitchen/org/qwen", "unload kitchen/org/qwen", "unload kitchen/org/qwen"}
	if !slices.Equal(*calls, want) {
		t.Errorf("peer calls = %q, want %q", *calls, want)
	}
	if local.unloadCalls.Load() != 0 {
		t.Error("a peer unload reached the local router")
	}
}

func TestServer_PeerModelAction_LocalModelStaysLocal(t *testing.T) {
	s, local, calls := newPeerActionTestServer(t)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/unload/local", nil))
	if w.Code != http.StatusOK || local.unloadCalls.Load() != 1 {
		t.Errorf("local unload: status = %d, local calls = %d", w.Code, local.unloadCalls.Load())
	}
	if len(*calls) != 0 {
		t.Errorf("local model was sent to a peer: %q", *calls)
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/load/nope", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown model: status = %d, want 404", w.Code)
	}
}

func TestServer_PeerModelAction_NeedsModelGrant(t *testing.T) {
	s, _, calls := newPeerActionTestServer(t)

	request := func(g grant.Grant) *http.Request {
		id := &auth.Identity{}
		id.Grants().Set(g)
		r := httptest.NewRequest(http.MethodPost, "/api/models/load/org/qwen", nil)
		r.SetPathValue("model", "org/qwen")
		return r.WithContext(auth.NewContext(r.Context(), id))
	}

	w := httptest.NewRecorder()
	s.handleAPILoadModel(w, request(grant.Model("local")))
	if w.Code != http.StatusForbidden {
		t.Errorf("load without the grant: status = %d, want 403", w.Code)
	}
	w = httptest.NewRecorder()
	s.handleAPIUnloadModel(w, request(grant.Model("local")))
	if w.Code != http.StatusForbidden {
		t.Errorf("unload without the grant: status = %d, want 403", w.Code)
	}
	if len(*calls) != 0 {
		t.Fatalf("peer was called without the grant: %q", *calls)
	}

	// The grant is checked against the qualified name, whichever name was used.
	w = httptest.NewRecorder()
	s.handleAPILoadModel(w, request(grant.Model("kitchen/**")))
	if w.Code != http.StatusOK || len(*calls) != 1 {
		t.Errorf("load with the grant: status = %d, calls = %q", w.Code, *calls)
	}
}
