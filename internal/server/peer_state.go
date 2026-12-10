package server

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

const (
	// peerStateInterval is how often the peers are asked for their model
	// states while a client is watching.
	peerStateInterval = 10 * time.Second
	// peerStateTimeout bounds one round, so an unreachable peer does not
	// delay the next.
	peerStateTimeout = 4 * time.Second
)

// peerStateWatch keeps the state of peer models current while at least one
// client is watching the model feed, and knows nothing otherwise: peers are
// not polled for a dashboard nobody has open.
type peerStateWatch struct {
	mu       sync.Mutex
	watchers int
	stop     context.CancelFunc
	states   map[string]router.PeerModelState
	// refresh asks the running loop for a round now. It holds at most one
	// pending request.
	refresh chan struct{}
}

// watchPeerStates registers a client of the model feed and returns a function
// that unregisters it. The first client starts the polling loop and the last
// one stops it.
func (s *Server) watchPeerStates() (release func()) {
	if len(s.cfg.Peers) == 0 {
		return func() {}
	}
	w := &s.peerStates
	w.mu.Lock()
	defer w.mu.Unlock()
	w.watchers++
	if w.watchers == 1 {
		ctx, cancel := context.WithCancel(s.shutdownCtx)
		w.stop = cancel
		w.refresh = make(chan struct{}, 1)
		go s.pollPeerStates(ctx, w.refresh)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.watchers--
			if w.watchers == 0 {
				w.stop()
				w.states = nil
			}
		})
	}
}

func (s *Server) pollPeerStates(ctx context.Context, refresh <-chan struct{}) {
	ticker := time.NewTicker(peerStateInterval)
	defer ticker.Stop()
	for {
		s.updatePeerStates(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-refresh:
			ticker.Reset(peerStateInterval)
		}
	}
}

// updatePeerStates runs one round and emits PeerStateChangedEvent if any
// model's state changed. A round that outlives its watch is discarded.
func (s *Server) updatePeerStates(ctx context.Context) {
	roundCtx, cancel := context.WithTimeout(ctx, peerStateTimeout)
	states := s.peer.ModelStates(roundCtx)
	cancel()

	w := &s.peerStates
	w.mu.Lock()
	if ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	changed := !maps.EqualFunc(w.states, states, router.PeerModelState.Equal)
	w.states = states
	w.mu.Unlock()

	if changed {
		event.Emit(swaputil.PeerStateChangedEvent{})
	}
}

// refreshPeerStates asks for a round now instead of at the next interval,
// e.g. after a peer model was told to load. It does nothing when no client
// is watching.
func (s *Server) refreshPeerStates() {
	w := &s.peerStates
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watchers == 0 {
		return
	}
	select {
	case w.refresh <- struct{}{}:
	default:
	}
}

// peerModelState returns the last known state of a peer model by qualified
// name. ok is false when its peer reports none or nobody is watching.
func (s *Server) peerModelState(fqn string) (router.PeerModelState, bool) {
	w := &s.peerStates
	w.mu.Lock()
	defer w.mu.Unlock()
	state, ok := w.states[fqn]
	return state, ok
}
