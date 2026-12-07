package sqlite

import (
	"ai-pm-system/internal/domain"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWebSessionCASSerializesAcrossConnectionsAndNeverResurrectsLogout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	before := domain.WebSession{Hash: "one-session", Namespace: "source", User: domain.User{ID: "employee"}, ExpiresAt: domain.Now() + 60000, ProviderState: []byte("opaque-old")}
	if err := db.PutWebSession(ctx, before); err != nil {
		t.Fatal(err)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		conn := db
		if i%2 == 1 {
			conn = other
		}
		wg.Go(func() {
			next := before
			next.ProviderState = []byte("opaque-new")
			if err := conn.CompareAndSwapWebSession(ctx, before, next); err == nil {
				winners.Add(1)
			} else if !errors.Is(err, domain.ErrConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatal("CAS winners", winners.Load())
	}
	sessions, err := db.ListWebSessions(ctx)
	if err != nil || len(sessions) != 1 {
		t.Fatal("live sessions", err)
	}
	current := sessions[0]
	if err := db.DeleteWebSession(ctx, current.Hash); err != nil {
		t.Fatal(err)
	}
	next := current
	next.ExpiresAt += 60000
	if err := db.CompareAndSwapWebSession(ctx, current, next); !errors.Is(err, domain.ErrConflict) {
		t.Fatal("logout resurrected", err)
	}
	before.Hash = "expired"
	before.ExpiresAt = domain.Now() - 1
	if err := db.PutWebSession(ctx, before); err != nil {
		t.Fatal(err)
	}
	next = before
	next.ExpiresAt = domain.Now() + 60000
	if err := db.CompareAndSwapWebSession(ctx, before, next); !errors.Is(err, domain.ErrConflict) {
		t.Fatal("expired session revived", err)
	}
	sessions, err = db.ListWebSessions(ctx)
	if err != nil || len(sessions) != 0 {
		t.Fatal("expired session listed", err)
	}
}
