package pkg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/sessions"
	"github.com/labstack/echo-contrib/session"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent/enttest"
	_ "github.com/mattn/go-sqlite3"
)

// staleSessionCookie returns a session cookie for userID signed with a key the
// server under test does not use, like one left over from a reset database or
// from another Janus running on the same host.
func staleSessionCookie(t *testing.T, userID int) *http.Cookie {
	t.Helper()
	old := sessions.NewCookieStore([]byte("a-previous-session-key"))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s, err := old.New(req, sessionName)
	if err != nil {
		t.Fatal(err)
	}
	s.Values["userID"] = userID
	s.Values["globalRole"] = "admin"
	if err := s.Save(req, rec); err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one cookie, got %d", len(cookies))
	}
	return cookies[0]
}

func TestUnreadableSessionCookieStartsFreshSession(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:stalesession?mode=memory&_fk=1")
	defer client.Close()
	ctx := context.Background()
	hash, err := hashAndSaltPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	u := client.User.Create().SetEmail("local@example.com").SetEncryptedPassword(hash).SetAPIKey(generateLongString()).SaveX(ctx)
	client.AuthConfig.Create().SetSessionKey([]byte("test-session-key")).SaveX(ctx)
	lastAuthConfig = nil
	defer func() { lastAuthConfig = nil }()

	store := sessions.NewCookieStore([]byte("test-session-key"))
	e := echo.New()
	registerRenderer(e, Config{})
	e.Use(session.Middleware(store))
	e.POST("/login", loginForm(client, &Config{}))
	e.GET("/logout", destroySession)
	e.GET("/private", func(c echo.Context) error { return c.String(http.StatusOK, "secret") }, middlewareMustBeLoggedIn(client))

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		req.AddCookie(staleSessionCookie(t, u.ID))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	t.Run("password sign-in succeeds", func(t *testing.T) {
		form := url.Values{"email": {"local@example.com"}, "password": {"correct-password"}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		rec := serve(req)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
			t.Fatalf("status = %d, location = %q; want 302 to /", rec.Code, rec.Header().Get("Location"))
		}
		// The replacement cookie must be readable with the server's own key.
		check := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, c := range rec.Result().Cookies() {
			check.AddCookie(c)
		}
		s, err := store.Get(check, sessionName)
		if err != nil {
			t.Fatalf("new session cookie does not decode: %v", err)
		}
		if s.Values["userID"] != u.ID {
			t.Errorf("userID in new session = %v, want %d", s.Values["userID"], u.ID)
		}
	})

	t.Run("sign-out succeeds", func(t *testing.T) {
		rec := serve(httptest.NewRequest(http.MethodGet, "/logout", nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
			t.Fatalf("status = %d, location = %q; want 302 to /login", rec.Code, rec.Header().Get("Location"))
		}
	})

	t.Run("does not authenticate", func(t *testing.T) {
		rec := serve(httptest.NewRequest(http.MethodGet, "/private", nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
			t.Fatalf("status = %d, location = %q; want 302 to /login", rec.Code, rec.Header().Get("Location"))
		}
	})
}
