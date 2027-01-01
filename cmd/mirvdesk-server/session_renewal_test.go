package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func loginSession(t *testing.T, h http.Handler) string {
	t.Helper()
	rr := request(t, h, http.MethodPost, "/api/login",
		`{"username":"vladimir","password":"very-strong-password","type":"account","id":"123","uuid":"abc","deviceInfo":{"os":"linux"}}`, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rr.Code, rr.Body.String())
	}
	payload := struct {
		Token string `json:"access_token"`
	}{}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Token == "" {
		t.Fatal("missing access token")
	}
	return payload.Token
}

func sessionExpiry(t *testing.T, st *store) int64 {
	t.Helper()
	var expires int64
	if err := st.db.QueryRow(`SELECT expires_at FROM sessions ORDER BY id DESC LIMIT 1`).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	return expires
}

func setSessionExpiry(t *testing.T, st *store, expires int64) {
	t.Helper()
	if _, err := st.db.Exec(`UPDATE sessions SET expires_at=?`, expires); err != nil {
		t.Fatal(err)
	}
}

func TestSessionUsesOriginalThirtyDayTTLAndIdleExpiry(t *testing.T) {
	_, stg := newTestState(t)
	u, err := stg.createUser("vladimir", "very-strong-password", "Vladimir", false)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	stg.now = func() time.Time { return clock }

	token, err := stg.createSession(u.ID, "123", "abc")
	if err != nil {
		t.Fatal(err)
	}
	var createdAt, expiresAt int64
	if err := stg.db.QueryRow(`SELECT created_at,expires_at FROM sessions ORDER BY id DESC LIMIT 1`).
		Scan(&createdAt, &expiresAt); err != nil {
		t.Fatal(err)
	}
	if createdAt != clock.Unix() || expiresAt-createdAt != int64(sessionTTL.Seconds()) {
		t.Fatalf("new session TTL changed: created=%d expires=%d want %d", createdAt, expiresAt, int64(sessionTTL.Seconds()))
	}

	// Repeated requests do not compound beyond 30 days from that request.
	clock = clock.Add(sessionTTL - time.Second)
	if _, err := stg.userByToken(token); err != nil {
		t.Fatalf("session rejected before original deadline: %v", err)
	}
	firstRenewal := sessionExpiry(t, stg)
	if firstRenewal != clock.Add(sessionTTL).Unix() {
		t.Fatalf("renewal = %d, want %d", firstRenewal, clock.Add(sessionTTL).Unix())
	}
	clock = clock.Add(time.Second)
	if _, err := stg.userByToken(token); err != nil {
		t.Fatalf("renewed session rejected: %v", err)
	}
	expectedRenewal := clock.Add(sessionTTL).Unix()
	if got := sessionExpiry(t, stg); got != expectedRenewal {
		t.Fatalf("renewal after one second = %d, want %d", got, expectedRenewal)
	}
	if _, err := stg.userByToken(token); err != nil {
		t.Fatalf("same-instant renewed session rejected: %v", err)
	}
	if got := sessionExpiry(t, stg); got != expectedRenewal {
		t.Fatalf("same-instant renewal compounded: got %d want %d", got, expectedRenewal)
	}

	// Without authenticated activity, idle expiry is unchanged and rejected.
	clock = clock.Add(sessionTTL)
	beforeReject := sessionExpiry(t, stg)
	if _, err := stg.userByToken(token); !errors.Is(err, errInvalidSession) {
		t.Fatalf("idle session error = %v, want errInvalidSession", err)
	}
	if got := sessionExpiry(t, stg); got != beforeReject {
		t.Fatalf("idle rejection changed expiry: got %d want %d", got, beforeReject)
	}
}

func TestSessionSlidesOnAuthenticatedUse(t *testing.T) {
	st, stg := newTestState(t)
	if _, err := stg.createAdmin("vladimir", "very-strong-password", "Vladimir"); err != nil {
		t.Fatal(err)
	}
	h := st.handler()
	token := loginSession(t, h)
	now := time.Now().Unix()
	setSessionExpiry(t, stg, now+3600)

	rr := request(t, h, http.MethodPost, "/api/currentUser", `{"id":"123","uuid":"abc"}`, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("current user: %d %s", rr.Code, rr.Body.String())
	}
	expires := sessionExpiry(t, stg)
	minExpiry := now + int64(sessionTTL.Seconds()) - 60
	maxExpiry := now + int64(sessionTTL.Seconds()) + 60
	if expires < minExpiry || expires > maxExpiry {
		t.Fatalf("session was not extended to the sliding TTL: got %d want %d..%d", expires, minExpiry, maxExpiry)
	}

	setSessionExpiry(t, stg, now+7200)
	rr = request(t, h, http.MethodGet, "/api/ab", "", token)
	if rr.Code != http.StatusOK {
		t.Fatalf("address book: %d %s", rr.Code, rr.Body.String())
	}
	if expires = sessionExpiry(t, stg); expires < minExpiry {
		t.Fatalf("address book request did not renew session: got %d want >= %d", expires, minExpiry)
	}
}

func TestExpiredSessionIsRejectedWithoutRenewal(t *testing.T) {
	st, stg := newTestState(t)
	if _, err := stg.createAdmin("vladimir", "very-strong-password", "Vladimir"); err != nil {
		t.Fatal(err)
	}
	h := st.handler()
	token := loginSession(t, h)
	expired := time.Now().Unix() - 10
	setSessionExpiry(t, stg, expired)

	rr := request(t, h, http.MethodPost, "/api/currentUser", `{}`, token)
	if rr.Code != http.StatusUnauthorized || !strings.Contains(rr.Body.String(), "invalid or expired session") {
		t.Fatalf("expired session accepted: %d %s", rr.Code, rr.Body.String())
	}
	if got := sessionExpiry(t, stg); got != expired {
		t.Fatalf("expired session expiry was modified: got %d want %d", got, expired)
	}
	if _, err := stg.userByToken(token); !errors.Is(err, errInvalidSession) {
		t.Fatalf("expired token error = %v, want errInvalidSession", err)
	}
}

func TestLogoutRevokesSlideRenewedSession(t *testing.T) {
	st, stg := newTestState(t)
	if _, err := stg.createAdmin("vladimir", "very-strong-password", "Vladimir"); err != nil {
		t.Fatal(err)
	}
	h := st.handler()
	token := loginSession(t, h)
	setSessionExpiry(t, stg, time.Now().Unix()+60)
	if rr := request(t, h, http.MethodPost, "/api/currentUser", `{}`, token); rr.Code != http.StatusOK {
		t.Fatalf("renew: %d %s", rr.Code, rr.Body.String())
	}
	if rr := request(t, h, http.MethodPost, "/api/logout", `{}`, token); rr.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", rr.Code, rr.Body.String())
	}
	if rr := request(t, h, http.MethodPost, "/api/currentUser", `{}`, token); rr.Code != http.StatusUnauthorized {
		t.Fatalf("logged out session still valid: %d %s", rr.Code, rr.Body.String())
	}
}

func TestDisabledAccountSessionIsNotRenewed(t *testing.T) {
	st, stg := newTestState(t)
	u, err := stg.createUser("vladimir", "very-strong-password", "Vladimir", false)
	if err != nil {
		t.Fatal(err)
	}
	token, err := stg.createSession(u.ID, "123", "abc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stg.db.Exec(`UPDATE users SET status=0 WHERE id=?`, u.ID); err != nil {
		t.Fatal(err)
	}
	nearExpiry := time.Now().Unix() + 3600
	setSessionExpiry(t, stg, nearExpiry)
	rr := request(t, st.handler(), http.MethodPost, "/api/currentUser", `{}`, token)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("disabled account session accepted: %d %s", rr.Code, rr.Body.String())
	}
	if got := sessionExpiry(t, stg); got != nearExpiry {
		t.Fatalf("disabled account session expiry was modified: got %d want %d", got, nearExpiry)
	}
}

func TestConcurrentAuthenticatedRequestsRenewSession(t *testing.T) {
	st, stg := newTestState(t)
	if _, err := stg.createAdmin("vladimir", "very-strong-password", "Vladimir"); err != nil {
		t.Fatal(err)
	}
	h := st.handler()
	token := loginSession(t, h)
	now := time.Now().Unix()
	setSessionExpiry(t, stg, now+60)

	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan string, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/api/currentUser", strings.NewReader(`{}`))
			r.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			if rr.Code != http.StatusOK {
				errs <- rr.Body.String()
			}
		}()
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, "/api/ab", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			if rr.Code != http.StatusOK {
				errs <- rr.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for body := range errs {
		t.Fatalf("concurrent authenticated request failed: %s", body)
	}
	if got := sessionExpiry(t, stg); got < now+int64(sessionTTL.Seconds())-60 {
		t.Fatalf("concurrent requests did not renew session: got %d", got)
	}
}

func TestSessionAndRenewalSurviveStoreRestart(t *testing.T) {
	dir := t.TempDir()
	stg, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stg.createAdmin("vladimir", "very-strong-password", "Vladimir"); err != nil {
		_ = stg.close()
		t.Fatal(err)
	}
	u, err := stg.authenticate("vladimir", "very-strong-password")
	if err != nil {
		_ = stg.close()
		t.Fatal(err)
	}
	token, err := stg.createSession(u.ID, "123", "abc")
	if err != nil {
		_ = stg.close()
		t.Fatal(err)
	}
	if err := stg.close(); err != nil {
		t.Fatal(err)
	}

	stg, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stg.close() })
	st := &state{hbbs: &child{up: true}, hbbr: &child{up: true}, store: stg}
	h := st.handler()
	now := time.Now().Unix()
	setSessionExpiry(t, stg, now+3600)
	if rr := request(t, h, http.MethodPost, "/api/currentUser", `{}`, token); rr.Code != http.StatusOK {
		t.Fatalf("restored session rejected: %d %s", rr.Code, rr.Body.String())
	}
	// Close and reopen again to confirm the renewed expiry is durable.
	renewed := sessionExpiry(t, stg)
	if err := stg.close(); err != nil {
		t.Fatal(err)
	}
	stg, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.store = stg
	if got := sessionExpiry(t, stg); got < renewed {
		t.Fatalf("renewed expiry was not persisted: got %d want >= %d", got, renewed)
	}
	if rr := request(t, h, http.MethodPost, "/api/currentUser", `{}`, token); rr.Code != http.StatusOK {
		t.Fatalf("renewed session lost after restart: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAuthenticationStoreFailureIsTemporary(t *testing.T) {
	st, stg := newTestState(t)
	if _, err := stg.createAdmin("vladimir", "very-strong-password", "Vladimir"); err != nil {
		t.Fatal(err)
	}
	h := st.handler()
	token := loginSession(t, h)
	if err := stg.close(); err != nil {
		t.Fatal(err)
	}
	rr := request(t, h, http.MethodPost, "/api/currentUser", `{}`, token)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("store failure returned %d %s, want 503", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "authentication temporarily unavailable") {
		t.Fatalf("unexpected store failure body: %s", rr.Body.String())
	}
}
