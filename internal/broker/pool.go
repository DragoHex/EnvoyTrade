package broker

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

// Resolver resolves a Broker for an account ID.
type Resolver interface {
	ResolveBroker(ctx context.Context, accountID uuid.UUID) (Broker, error)
}

// ResolverFunc adapts a regular function to the Resolver interface.
type ResolverFunc func(ctx context.Context, accountID uuid.UUID) (Broker, error)

// ResolveBroker calls f(ctx, accountID).
func (f ResolverFunc) ResolveBroker(ctx context.Context, accountID uuid.UUID) (Broker, error) {
	return f(ctx, accountID)
}

// AccountPool caches instantiated Broker instances per account ID (Tier 2 cache).
// It is fully thread-safe for concurrent reads and writes, avoiding redundant
// credential lookups while allowing underlying HTTP connections to be reused.
// Slow cache-miss resolutions are serialized per account rather than across the
// entire pool so one slow or failing account never stalls unrelated accounts.
type AccountPool struct {
	mu        sync.RWMutex
	brokers   map[uuid.UUID]Broker
	acctLocks map[uuid.UUID]*sync.Mutex
	evictGen  map[uuid.UUID]uint64
	globalGen uint64
	resolver  Resolver
}

// NewAccountPool creates a new AccountPool with the given underlying resolver.
func NewAccountPool(resolver Resolver) *AccountPool {
	return &AccountPool{
		brokers:   make(map[uuid.UUID]Broker),
		acctLocks: make(map[uuid.UUID]*sync.Mutex),
		evictGen:  make(map[uuid.UUID]uint64),
		resolver:  resolver,
	}
}

// ResolveBroker returns the cached Broker for accountID, or lazily constructs and caches it.
func (p *AccountPool) ResolveBroker(ctx context.Context, accountID uuid.UUID) (Broker, error) {
	p.mu.RLock()
	b, ok := p.brokers[accountID]
	p.mu.RUnlock()
	if ok {
		return b, nil
	}

	acctMu := p.accountLock(accountID)
	acctMu.Lock()
	defer acctMu.Unlock()

	p.mu.RLock()
	if b, ok = p.brokers[accountID]; ok {
		p.mu.RUnlock()
		return b, nil
	}
	startGlobalGen := p.globalGen
	startAcctGen := p.evictGen[accountID]
	p.mu.RUnlock()

	fresh, err := p.resolver.ResolveBroker(ctx, accountID)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.globalGen == startGlobalGen && p.evictGen[accountID] == startAcctGen {
		p.brokers[accountID] = fresh
	}
	p.mu.Unlock()
	return fresh, nil
}

func (p *AccountPool) accountLock(accountID uuid.UUID) *sync.Mutex {
	p.mu.RLock()
	m, ok := p.acctLocks[accountID]
	p.mu.RUnlock()
	if ok {
		return m
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if m, ok = p.acctLocks[accountID]; !ok {
		m = &sync.Mutex{}
		p.acctLocks[accountID] = m
	}
	return m
}

// Evict removes an account's Broker from the cache (e.g. on token refresh or credential update).
func (p *AccountPool) Evict(accountID uuid.UUID) {
	p.mu.Lock()
	delete(p.brokers, accountID)
	p.evictGen[accountID]++
	p.mu.Unlock()
}

// EvictAll clears all cached brokers.
func (p *AccountPool) EvictAll() {
	p.mu.Lock()
	p.brokers = make(map[uuid.UUID]Broker)
	p.globalGen++
	p.mu.Unlock()
}

// Count returns the number of currently cached brokers.
func (p *AccountPool) Count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.brokers)
}
