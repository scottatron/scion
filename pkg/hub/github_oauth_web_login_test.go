package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const githubOAuthAuthorizePath = "/api/v1/github-oauth/authorize?returnTo=%2Fprofile"

func newGitHubOAuthWebLoginServer(t *testing.T) (*WebServer, http.Handler, *bool) {
	t.Helper()
	ws := newTestWebServer(t, WebServerConfig{})
	tokenSvc, err := NewUserTokenService(UserTokenConfig{})
	if err != nil {
		t.Fatalf("NewUserTokenService: %v", err)
	}
	ws.SetUserTokenService(tokenSvc)
	reached := new(bool)
	ws.MountHubAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = true
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized"}}`))
	}), func(ctx context.Context) error { return nil })
	return ws, ws.Handler(), reached
}

func assertReturnToSaved(t *testing.T, ws *WebServer, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	sess, err := ws.sessionStore.Get(req, webSessionName)
	if err != nil {
		t.Fatalf("session Get: %v", err)
	}
	if got, _ := sess.Values[sessKeyReturnTo].(string); got != want {
		t.Errorf("returnTo = %q, want %q", got, want)
	}
}

func TestGitHubOAuthWebLogin_UnauthenticatedBrowserRedirectsToLogin(t *testing.T) {
	ws, handler, reached := newGitHubOAuthWebLoginServer(t)
	req := httptest.NewRequest(http.MethodGet, githubOAuthAuthorizePath, nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/auth/login") {
		t.Errorf("Location = %q, want /auth/login...", loc)
	}
	if *reached {
		t.Error("request must not reach the hub API")
	}
	assertReturnToSaved(t, ws, rec, githubOAuthAuthorizePath)
}

func TestGitHubOAuthWebLogin_ExpiredBrowserSessionRedirectsToLogin(t *testing.T) {
	ws, handler, reached := newGitHubOAuthWebLoginServer(t)

	setupReq := httptest.NewRequest(http.MethodGet, "/", nil)
	setupRec := httptest.NewRecorder()
	sess, err := ws.sessionStore.Get(setupReq, webSessionName)
	if err != nil {
		t.Fatalf("session Get: %v", err)
	}
	sess.Values[sessKeyUserID] = "u1"
	sess.Values[sessKeyUserEmail] = "u@example.com"
	sess.Values[sessKeyHubAccessToken] = "not-a-valid-token"
	if err := sess.Save(setupReq, setupRec); err != nil {
		t.Fatalf("session Save: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, githubOAuthAuthorizePath, nil)
	req.Header.Set("Accept", "text/html")
	for _, c := range setupRec.Result().Cookies() {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/auth/login") {
		t.Errorf("Location = %q, want /auth/login...", loc)
	}
	if *reached {
		t.Error("request must not reach the hub API")
	}
	assertReturnToSaved(t, ws, rec, githubOAuthAuthorizePath)
}

func TestGitHubOAuthWebLogin_NonBrowserGets401JSON(t *testing.T) {
	_, handler, _ := newGitHubOAuthWebLoginServer(t)
	req := httptest.NewRequest(http.MethodGet, githubOAuthAuthorizePath, nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("unexpected redirect to %q", loc)
	}
}
