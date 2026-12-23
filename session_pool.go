package main

import (
	"context"
	"sync"
	"time"
)

// A gate serializes operations on one UUID. A separate limit bounds the number
// of live children, including warm idle processes. Never hold mu during a turn.
type gate struct {
	token  chan struct{}
	refs   int
	cancel context.CancelFunc
}

type sessionPool struct {
	mu           sync.Mutex
	gates        map[string]*gate
	warm         map[string]*claudeProcess
	retiring     map[string]bool
	slots, limit int
	idle         time.Duration
	changed      chan struct{}
}

func newPool(c Config) *sessionPool {
	if c.MaxProcesses <= 0 {
		c.MaxProcesses = 3
	}
	if c.IdleMinutes <= 0 {
		c.IdleMinutes = 15
	}
	return &sessionPool{limit: c.MaxProcesses, idle: time.Duration(c.IdleMinutes) * time.Minute,
		gates: make(map[string]*gate), warm: make(map[string]*claudeProcess), retiring: make(map[string]bool), changed: make(chan struct{})}
}

func (p *sessionPool) status(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gates[id] != nil {
		return "busy"
	}
	if w := p.warm[id]; w != nil && w.alive() {
		return "open"
	}
	return "closed"
}

func (p *sessionPool) stop(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.gates[id]; g != nil && g.cancel != nil {
		g.cancel()
	}
}

// Non-waiting management operations return a conflict during a turn.
func (p *sessionPool) enter(ctx context.Context, id string, wait bool) (context.Context, func()) {
	p.mu.Lock()
	g := p.gates[id]
	if g == nil {
		g = &gate{token: make(chan struct{}, 1)}
		p.gates[id] = g
	} else if !wait {
		p.mu.Unlock()
		return ctx, nil
	}
	g.refs++
	p.mu.Unlock()
	drop := func() {
		g.refs--
		if g.refs == 0 {
			delete(p.gates, id)
		}
	}
	select {
	case <-ctx.Done():
		p.mu.Lock()
		drop()
		p.mu.Unlock()
		return ctx, nil
	case g.token <- struct{}{}:
	}
	ctx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	g.cancel = cancel
	p.mu.Unlock()
	return ctx, func() {
		cancel()
		p.mu.Lock()
		defer p.mu.Unlock()
		g.cancel = nil
		drop()
		<-g.token
	}
}

func (p *sessionPool) notify() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// Take an idle process or reserve a slot for a new one. Under pressure
// reclaim the oldest idle process instead of waiting for its idle deadline.
func (p *sessionPool) take(ctx context.Context, id string) (*claudeProcess, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if p.retiring[id] {
			ch := p.changed
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ch:
				continue
			}
		}
		if w := p.warm[id]; w != nil {
			w.expiry.Stop()
			delete(p.warm, id)
			p.mu.Unlock()
			return w, nil
		}
		if p.slots < p.limit {
			p.slots++
			p.mu.Unlock()
			return nil, nil
		}
		var oldest *claudeProcess
		for _, w := range p.warm {
			if oldest == nil || w.last.Before(oldest.last) {
				oldest = w
			}
		}
		if oldest != nil {
			p.retire(oldest)
			return nil, nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (p *sessionPool) put(w *claudeProcess) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w == nil {
		p.slots--
	} else {
		w.last = time.Now()
		p.warm[w.id] = w
		stamp, id := w.last, w.id
		w.expiry = time.AfterFunc(p.idle, func() { p.closeIdle(id, stamp) })
	}
	p.notify()
}

func (p *sessionPool) closeIdle(id string, stamp time.Time) {
	p.mu.Lock()
	w := p.warm[id]
	if w == nil || (!stamp.IsZero() && w.last != stamp) {
		p.mu.Unlock()
		return
	}
	p.retire(w)
	p.put(nil)
}

// Called with mu held. Close outside the lock and prevent concurrent
// --resume of this UUID until its previous writer has exited.
func (p *sessionPool) retire(w *claudeProcess) {
	w.expiry.Stop()
	delete(p.warm, w.id)
	p.retiring[w.id] = true
	p.mu.Unlock()
	w.close()
	p.mu.Lock()
	delete(p.retiring, w.id)
	p.notify()
	p.mu.Unlock()
}

func (p *sessionPool) shutdown() {
	p.mu.Lock()
	var ids []string
	for id := range p.warm {
		ids = append(ids, id)
	}
	for _, g := range p.gates {
		if g.cancel != nil {
			g.cancel()
		}
	}
	p.mu.Unlock()
	for _, id := range ids {
		p.closeIdle(id, time.Time{})
	}
}
