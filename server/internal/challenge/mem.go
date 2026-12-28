package challenge

import (
	"sync"
	"time"
)

// MemStore — хранилище challenge в памяти (dev/тесты; ТЗ п.8: Redis/PG в
// проде, персистентность до 60 с достаточна и в памяти процесса).
type MemStore struct {
	mu    sync.Mutex
	items map[string]*Challenge
}

// NewMemStore — пустое хранилище.
func NewMemStore() *MemStore {
	return &MemStore{items: map[string]*Challenge{}}
}

func (m *MemStore) Create(ch *Challenge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *ch
	m.items[ch.ID] = &cp
	return nil
}

// Get — чтение без потребления.
func (m *MemStore) Get(id string) (*Challenge, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *ch
	return &cp, nil
}

// Consume — атомарное потребление (одноразовость).
func (m *MemStore) Consume(id string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.items[id]
	if !ok {
		return false, ErrNotFound
	}
	if ch.UsedAt != nil {
		return false, nil
	}
	now := at
	ch.UsedAt = &now
	return true, nil
}

func (m *MemStore) DeleteExpired(now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, ch := range m.items {
		if now.After(ch.ExpiresAt.Add(time.Minute)) {
			delete(m.items, id)
			n++
		}
	}
	return n, nil
}

// UsedCount — сколько challenge потреблено (тесты/метрики).
func (m *MemStore) UsedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, ch := range m.items {
		if ch.UsedAt != nil {
			n++
		}
	}
	return n
}
