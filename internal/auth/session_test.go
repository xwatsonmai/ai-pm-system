package auth

import (
	"ai-pm-system/internal/domain"
	"ai-pm-system/internal/storage/sqlite"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type lifecycleFixture struct {
	renew  func(context.Context, domain.WebSession) (domain.WebSession, error)
	revoke func(context.Context, domain.WebSession)
}

func (f lifecycleFixture) RenewSession(ctx context.Context, s domain.WebSession) (domain.WebSession, error) {
	return f.renew(ctx, s)
}
func (f lifecycleFixture) RevokeSession(ctx context.Context, s domain.WebSession) { f.revoke(ctx, s) }

func TestSessionLifecycleCookieTemporaryFailureAndLocalLogout(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	m := &Manager{store: db, namespace: "fixture-source", SessionCookie: "fixture-cookie", settings: Settings{PublicURL: "https://workspace.example/app"}}
	calls, revocations := 0, 0
	var renewErr error
	m.Sessions = lifecycleFixture{
		renew: func(ctx context.Context, s domain.WebSession) (domain.WebSession, error) {
			calls++
			if renewErr != nil {
				return domain.WebSession{}, renewErr
			}
			next := s
			next.ExpiresAt = time.Now().Add(7 * 24 * time.Hour).UnixMilli()
			return next, db.CompareAndSwapWebSession(ctx, s, next)
		},
		revoke: func(ctx context.Context, s domain.WebSession) {
			revocations++
			if _, err := db.GetWebSession(ctx, s.Hash); !errors.Is(err, domain.ErrNotFound) {
				t.Error("remote revocation ran before local logout")
			}
		},
	}
	issued := httptest.NewRecorder()
	if err := m.Issue(ctx, issued, httptest.NewRequest("GET", "https://workspace.example/app/auth/callback", nil), Identity{User: domain.User{ID: "employee"}, ExpiresAt: time.Now().Add(time.Hour), ProviderState: []byte("opaque-encrypted-provider-state")}); err != nil {
		t.Fatal(err)
	}
	cookie := issued.Result().Cookies()[0]
	handled := 0
	var servedRequest *http.Request
	handler := m.ManageSessions(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handled++
		servedRequest = r
		if _, err := m.Session(r); err != nil {
			t.Error(err)
		}
		if _, err := m.User(r); err != nil {
			t.Error(err)
		}
		w.WriteHeader(204)
	}))
	request := func() *http.Request {
		r := httptest.NewRequest("GET", "https://workspace.example/app/api/projects", nil)
		r.AddCookie(cookie)
		return r
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request())
	if calls == 0 || handled != 1 || w.Code != 204 {
		t.Fatal("session renewal failed", calls, handled, w.Code)
	}
	renewed := w.Result().Cookies()
	if len(renewed) != 1 || renewed[0].Value != cookie.Value || renewed[0].Path != "/app/" || !renewed[0].Secure || !renewed[0].HttpOnly || renewed[0].SameSite != http.SameSiteLaxMode || renewed[0].MaxAge < 6*24*3600 {
		t.Fatal("session cookie did not follow renewed deadline")
	}
	beforeBypass := calls
	renewErr = ErrSessionUnavailable
	// Independent MCP credentials and discovery must not depend on a browser's
	// upstream session renewal, even if a browser happens to send its cookie.
	for _, path := range []string{"/mcp", "/oauth/token", "/.well-known/oauth-authorization-server"} {
		r := httptest.NewRequest("POST", path, nil)
		r.AddCookie(cookie)
		bypass := m.ManageSessions(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
		recorder := httptest.NewRecorder()
		bypass.ServeHTTP(recorder, r)
		if recorder.Code != 204 || calls != beforeBypass {
			t.Fatal("MCP auth coupled to browser session", path, recorder.Code)
		}
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, request())
	if w.Code != 503 || handled != 1 || !strings.Contains(w.Body.String(), "session_unavailable") || strings.Contains(w.Body.String(), "opaque-encrypted") || len(w.Result().Cookies()) != 0 {
		t.Fatal("temporary outage became logout or leaked state", w.Code, w.Body.String())
	}
	if err := m.Logout(httptest.NewRecorder(), request()); err != nil {
		t.Fatal(err)
	}
	if revocations != 1 {
		t.Fatal("provider credential not revoked")
	}
	// A stream reuses the same Request for its lifetime. It must still observe
	// a logout performed by another request after response headers were sent.
	if _, err := m.User(servedRequest); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("long-lived request cached an obsolete login", err)
	}
	if _, err := m.Session(request()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("logout session still accepted", err)
	}
}
