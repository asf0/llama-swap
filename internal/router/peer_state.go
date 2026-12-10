package router

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
)

// PeerModelState is the lifecycle state of a peer model, as the peer that
// runs it last reported.
type PeerModelState struct {
	// State is ready, starting, stopping or stopped, as for a local model.
	State string
	// LoadingProgress and LoadingMessage are set only while starting, when
	// the peer reports them.
	LoadingProgress *float64
	LoadingMessage  string
}

// Equal reports whether two states are the same.
func (s PeerModelState) Equal(o PeerModelState) bool {
	if s.State != o.State || s.LoadingMessage != o.LoadingMessage {
		return false
	}
	if s.LoadingProgress == nil || o.LoadingProgress == nil {
		return s.LoadingProgress == o.LoadingProgress
	}
	return *s.LoadingProgress == *o.LoadingProgress
}

// ModelStates asks each peer that is a llama-swap for its model list and
// returns the state of this instance's peer models, keyed by qualified name.
// A model is left out when its peer does not report a state for it or could
// not be reached, so a missing entry means "not known", never "stopped".
func (r *Peer) ModelStates(ctx context.Context) map[string]PeerModelState {
	states := make(map[string]PeerModelState)
	if r.shuttingDown.Load() {
		return states
	}
	r.inflight.Add(1)
	defer r.inflight.Done()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.shutdownCtx, cancel)()

	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, member := range r.members {
		if member.stateless.Load() || (member.upstream.Known() && member.upstream != hint.LlamaSwap) {
			continue
		}
		modelIDs := r.cfg.PeerModelIDs(member.peerID)
		if len(modelIDs) == 0 {
			continue
		}
		wg.Go(func() {
			reported, err := r.fetchModelStates(ctx, member)
			if err != nil {
				r.logger.Debugf("peer %s: model state fetch failed: %v", member.peerID, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, modelID := range modelIDs {
				if state, ok := reported[modelID]; ok {
					states[config.PeerModelFQN(member.peerID, modelID)] = state
				}
			}
		})
	}
	wg.Wait()
	return states
}

// fetchModelStates reads the state of every model in a peer's model list,
// keyed by the peer's own model ID. A list in which no entry has a status or
// comes from a llama-swap marks the peer stateless.
func (r *Peer) fetchModelStates(ctx context.Context, member *peerMember) (map[string]PeerModelState, error) {
	path := config.DefaultPeerCatalogPath
	if catalog := r.cfg.Peers[member.peerID].Catalog; catalog != nil && catalog.Path != "" {
		path = catalog.Path
	}
	body, err := fetchModelList(ctx, member, member.proxyURL.JoinPath(path))
	if err != nil {
		return nil, err
	}

	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Status *struct {
				Value string `json:"value"`
			} `json:"status"`
			Meta struct {
				LlamaSwap *struct {
					LoadingProgress *float64 `json:"loadingProgress"`
					LoadingMessage  string   `json:"loadingMessage"`
				} `json:"llamaswap"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}

	states := make(map[string]PeerModelState, len(list.Data))
	// A llama-swap that only relays its own peers lists no status either,
	// but marks its entries; it may gain local models later.
	llamaSwap := false
	for _, model := range list.Data {
		llamaSwap = llamaSwap || model.Meta.LlamaSwap != nil
		if model.Status == nil {
			continue
		}
		state, ok := peerStateFromStatus(model.Status.Value)
		if !ok {
			continue
		}
		s := PeerModelState{State: state}
		if state == "starting" && model.Meta.LlamaSwap != nil {
			s.LoadingProgress = model.Meta.LlamaSwap.LoadingProgress
			s.LoadingMessage = model.Meta.LlamaSwap.LoadingMessage
		}
		states[model.ID] = s
	}
	if len(list.Data) > 0 && len(states) == 0 && !llamaSwap {
		member.stateless.Store(true)
	}
	return states, nil
}

// peerStateFromStatus maps a /v1/models status value to a model state.
func peerStateFromStatus(value string) (string, bool) {
	switch value {
	case "loaded":
		return "ready", true
	case "starting":
		return "starting", true
	case "stopping":
		return "stopping", true
	case "unloaded":
		return "stopped", true
	}
	return "", false
}
