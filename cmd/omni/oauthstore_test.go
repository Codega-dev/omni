package main

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// memOAuthStore is an in-memory oauthStore with the same semantics as the
// Postgres one, so the flow tests run without a database.
type memOAuthStore struct {
	mu      sync.Mutex
	clients map[string]oauthClient
	grants  map[string]*oauthGrant // by id
	seq     int
	now     func() time.Time
}

func newMemOAuthStore() *memOAuthStore {
	return &memOAuthStore{clients: map[string]oauthClient{}, grants: map[string]*oauthGrant{}, now: time.Now}
}

func (m *memOAuthStore) insertClient(_ context.Context, c oauthClient) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clients[c.ClientID] = c
	return nil
}

func (m *memOAuthStore) client(_ context.Context, id string) (oauthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[id]
	if !ok {
		return oauthClient{}, errOAuthNoClient
	}
	return c, nil
}

func (m *memOAuthStore) insertCode(_ context.Context, g oauthGrant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	g.ID = fmt.Sprintf("grant-%d", m.seq)
	g.ExpiresAt = m.now().Add(oauthCodeTTL)
	g.CreatedAt = m.now()
	m.grants[g.ID] = &g
	return nil
}

func (m *memOAuthStore) withName(g *oauthGrant) oauthGrant {
	out := *g
	out.ClientName = g.ClientID
	if c, ok := m.clients[g.ClientID]; ok {
		out.ClientName = c.Name
	}
	return out
}

func (m *memOAuthStore) find(match func(*oauthGrant) bool) *oauthGrant {
	for _, g := range m.grants {
		if match(g) {
			return g
		}
	}
	return nil
}

func (m *memOAuthStore) grantByCode(_ context.Context, h string) (oauthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.find(func(g *oauthGrant) bool { return g.CodeHash == h }); g != nil {
		return m.withName(g), nil
	}
	return oauthGrant{}, errOAuthNoGrant
}

func (m *memOAuthStore) grantByRefresh(_ context.Context, h string) (oauthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.find(func(g *oauthGrant) bool { return g.RefreshHash == h }); g != nil {
		return m.withName(g), nil
	}
	return oauthGrant{}, errOAuthNoGrant
}

func (m *memOAuthStore) live(g *oauthGrant) bool {
	return g.RevokedAt == nil && g.ExpiresAt.After(m.now())
}

func (m *memOAuthStore) redeemCode(_ context.Context, codeHash, refreshHash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.find(func(g *oauthGrant) bool { return g.CodeHash == codeHash })
	if g == nil || g.CodeChallenge == "" || !m.live(g) {
		return false, nil
	}
	g.CodeChallenge, g.RefreshHash, g.ExpiresAt = "", refreshHash, m.now().Add(oauthRefreshTTL)
	return true, nil
}

func (m *memOAuthStore) rotateRefresh(_ context.Context, oldHash, newHash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.find(func(g *oauthGrant) bool { return g.RefreshHash == oldHash })
	if g == nil || g.CodeChallenge != "" || !m.live(g) {
		return false, nil
	}
	g.RefreshHash, g.ExpiresAt = newHash, m.now().Add(oauthRefreshTTL)
	return true, nil
}

func (m *memOAuthStore) revokeGrant(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.grants[id]; g != nil && g.RevokedAt == nil {
		t := m.now()
		g.RevokedAt = &t
	}
	return nil
}

func (m *memOAuthStore) userEmail(_ context.Context, userID string) (string, error) {
	return userID + "@example.com", nil
}

func (m *memOAuthStore) userGrants(_ context.Context, userID string) ([]oauthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []oauthGrant
	for _, g := range m.grants {
		if g.UserID == userID && g.CodeChallenge == "" && m.live(g) {
			out = append(out, m.withName(g))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *memOAuthStore) revokeUserGrant(_ context.Context, userID, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.grants[id]
	if g == nil || g.UserID != userID {
		return false, nil
	}
	if g.RevokedAt == nil {
		t := m.now()
		g.RevokedAt = &t
	}
	return true, nil
}

func (m *memOAuthStore) revokeAllUserGrants(_ context.Context, userID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, g := range m.grants {
		if g.UserID == userID && g.RevokedAt == nil {
			t := m.now()
			g.RevokedAt = &t
			n++
		}
	}
	return n, nil
}
