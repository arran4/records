// Package events provides a bounded, in-process pub/sub hub for lightweight
// authenticated invalidation hints (SSE). It never carries sensitive record
// payloads or acts as a general-purpose RPC bus.
package events

import (
	"errors"
	"sync"
)

const (
	DefaultMaxPerAccount = 8
	DefaultBufferSize    = 16
)

var ErrTooManyConnections = errors.New("too many concurrent event streams for account")

// Event is a minimal invalidation hint emitted to authorized subscribers.
type Event struct {
	Type     string `json:"type"`                // record_updated | notification
	RecordID string `json:"record_id,omitempty"` // optional record ID
	Kind     string `json:"kind,omitempty"`      // captured | proposal_submitted | info_requested | approved | evidence_retake
}

type subscriber struct {
	ch chan Event
}

// Hub fans out lightweight invalidation hints per account with strict bounds.
type Hub struct {
	mu            sync.Mutex
	maxPerAccount int
	bufferSize    int
	subs          map[string]map[*subscriber]struct{}
}

func NewHub(maxPerAccount, bufferSize int) *Hub {
	if maxPerAccount <= 0 {
		maxPerAccount = DefaultMaxPerAccount
	}
	if bufferSize <= 0 {
		bufferSize = DefaultBufferSize
	}
	return &Hub{
		maxPerAccount: maxPerAccount,
		bufferSize:    bufferSize,
		subs:          make(map[string]map[*subscriber]struct{}),
	}
}

func (h *Hub) Subscribe(accountID string) (<-chan Event, func(), error) {
	if accountID == "" {
		return nil, nil, errors.New("accountID required")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	acctSubs := h.subs[accountID]
	if len(acctSubs) >= h.maxPerAccount {
		return nil, nil, ErrTooManyConnections
	}
	if acctSubs == nil {
		acctSubs = make(map[*subscriber]struct{})
		h.subs[accountID] = acctSubs
	}
	sub := &subscriber{ch: make(chan Event, h.bufferSize)}
	acctSubs[sub] = struct{}{}

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if m, ok := h.subs[accountID]; ok {
				if _, exists := m[sub]; exists {
					delete(m, sub)
					close(sub.ch)
				}
				if len(m) == 0 {
					delete(h.subs, accountID)
				}
			}
		})
	}
	return sub.ch, unsub, nil
}

// Publish sends ev to all active subscribers of accountID without blocking.
// Slow consumers drop hints rather than stalling database mutations.
func (h *Hub) Publish(accountID string, ev Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	acctSubs := h.subs[accountID]
	for sub := range acctSubs {
		select {
		case sub.ch <- ev:
		default:
		}
	}
}
