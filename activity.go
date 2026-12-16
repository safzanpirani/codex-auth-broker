package main

import (
	"context"
	"sync"
)

// Activity is independent of the limiter (which can be disabled) and of request
// logging. Open Responses sockets hold a slot even between generations.
type brokerActivity struct {
	mu    sync.Mutex
	http  int
	live  int
	open  int
	busy  int
	turns int
}

func (p *responsesProxy) concurrencyStats() map[string]any {
	stats := p.limiter.stats()
	a := &p.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	stats["active_generations"] = a.http + a.turns
	stats["open_websockets"] = a.open + a.live
	stats["idle_websockets"] = a.open - a.busy
	stats["live_websockets"] = a.live
	return stats
}

func (p *responsesProxy) acquireGeneration(ctx context.Context) (func(), *dispatchFailure) {
	release, failure := p.acquireUpstreamSlot(ctx)
	if failure != nil {
		return nil, failure
	}
	a := &p.activity
	a.mu.Lock()
	a.http++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.http--
		a.mu.Unlock()
		release()
	}, nil
}

func (a *brokerActivity) addLive(delta int) {
	a.mu.Lock()
	a.live += delta
	a.mu.Unlock()
}

// The same lock protects turn admission and the transition to idle on shutdown.
// Neither a quiet interval nor a client cancellation is a terminal event.
type responseSocket struct {
	activity *brokerActivity
	stopping <-chan struct{}
	turns    int
	idle     chan struct{} // non-nil only after the server starts draining
}

func (a *brokerActivity) openSocket(stopping <-chan struct{}) *responseSocket {
	a.mu.Lock()
	a.open++
	a.mu.Unlock()
	return &responseSocket{activity: a, stopping: stopping}
}

func (s *responseSocket) disconnect() {
	a := s.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open--
	if s.turns > 0 {
		a.busy--
		a.turns -= s.turns
	}
}

func (s *responseSocket) startTurn() bool {
	a := s.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	// The server can stop before this socket's owner runs drain, including
	// while an already admitted handshake is still in progress.
	select {
	case <-s.stopping:
		return false
	default:
	}
	if s.turns == 0 {
		a.busy++
	}
	s.turns++
	a.turns++
	return true
}

func (s *responseSocket) delivered() {
	a := s.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	if s.turns == 0 {
		return
	}
	s.turns--
	a.turns--
	if s.turns == 0 {
		a.busy--
		if s.idle != nil {
			close(s.idle)
		}
	}
}

func (s *responseSocket) drain() <-chan struct{} {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	s.idle = make(chan struct{})
	if s.turns == 0 {
		close(s.idle)
	}
	return s.idle
}
