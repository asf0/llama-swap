package server

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
