package pkg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/sessions"
	"github.com/labstack/echo-contrib/session"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent/enttest"
	_ "github.com/mattn/go-sqlite3"
)

func TestMiddlewareAPIAdminRequired(t *testing.T) {
	tests := []struct {
		name     string
		role     any
		wantCode int
	}{
		{name: "admin is allowed", role: "admin", wantCode: http.StatusOK},
		{name: "regular user is rejected", role: "user", wantCode: http.StatusForbidden},
		{name: "missing role is rejected", role: nil, wantCode: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := echo.New()
			rec := httptest.NewRecorder()
			c := e.NewContext(httptest.NewRequest(http.MethodDelete, "/api/v1/project/1", nil), rec)
			if tt.role != nil {
				c.Set("globalRole", tt.role)
			}
			handler := middlewareAPIAdminRequired(func(c echo.Context) error {
				return c.NoContent(http.StatusOK)
			})
			if err := handler(c); err != nil {
				t.Fatalf("handler error = %v", err)
			}
			if rec.Code != tt.wantCode {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantCode)
			}
		})
	}
}

func TestHtmxJobHistoryOutputRequiresProjectAccess(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:htmxoutput?mode=memory&_fk=1")
	defer client.Close()
	ctx := context.Background()
	u := client.User.Create().SetEmail("viewer@example.com").SetEncryptedPassword([]byte("hash")).SetAPIKey(generateLongString()).SaveX(ctx)
	p := client.Project.Create().SetName("restricted").SetDescription("").SaveX(ctx)
	j := client.Job.Create().
		SetName("job").
		SetScript("echo hi").
		SetLastEditTime(time.Now()).
		SetLastRunTime(time.Now()).
		SetNextCronRunTime(time.Now()).
		SetProject(p).
		SaveX(ctx)
	h := client.JobHistory.Create().
		SetProject(p).
		SetJob(j).
		SetWasSuccessful(false).
		SetDurationMs(0).
		SetExitCode(0).
		SetTriggeredByEmail("someone@example.com").
		SetTriggeredByID(0).
		SaveX(ctx)
	startJobOutput(h.ID)
	appendJobOutput(h.ID, "sensitive line")
	defer removeJobOutput(h.ID)

	e := echo.New()
	registerRenderer(e, Config{})
	request := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
		c.SetParamNames("history_id")
		c.SetParamValues(strconv.Itoa(h.ID))
		c.Set("userID", u.ID)
		if err := htmxJobHistoryOutput(client)(c); err != nil {
			t.Fatalf("handler error = %v", err)
		}
		return rec
	}

	rec := request()
	if rec.Code != http.StatusForbidden {
		t.Errorf("without project access: status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if strings.Contains(rec.Body.String(), "sensitive line") {
		t.Error("output leaked to a user without project access")
	}

	client.ProjectUser.Create().SetProject(p).SetUser(u).SetCanEdit(false).SaveX(ctx)
	rec = request()
	if rec.Code != http.StatusOK {
		t.Errorf("with project access: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if !strings.Contains(rec.Body.String(), "sensitive line") {
		t.Error("output missing for a user with project access")
	}
}

func TestLoginFormHonoursDisabledPasswordLogin(t *testing.T) {
	client := enttest.Open(t, "sqlite3", "file:loginform?mode=memory&_fk=1")
	defer client.Close()
	ctx := context.Background()
	hash, err := hashAndSaltPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	client.User.Create().SetEmail("local@example.com").SetEncryptedPassword(hash).SetAPIKey(generateLongString()).SaveX(ctx)
	authConfig := client.AuthConfig.Create().SetEnableSSO(true).SetDisablePasswordLogin(true).SetSessionKey([]byte("test-session-key")).SaveX(ctx)
	lastAuthConfig = nil
	defer func() { lastAuthConfig = nil }()

	e := echo.New()
	registerRenderer(e, Config{})
	e.Use(session.Middleware(sessions.NewCookieStore([]byte("test-session-key"))))
	e.POST("/login", loginForm(client, &Config{}))
	login := func() int {
		form := url.Values{"email": {"local@example.com"}, "password": {"correct-password"}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := login(); code != http.StatusForbidden {
		t.Errorf("password login disabled with SSO on: status = %d, want %d", code, http.StatusForbidden)
	}

	authConfig.Update().SetEnableSSO(false).SaveX(ctx)
	lastAuthConfig = nil
	if code := login(); code != http.StatusFound {
		t.Errorf("password login disabled with SSO off: status = %d, want %d", code, http.StatusFound)
	}

	authConfig.Update().SetEnableSSO(true).SetDisablePasswordLogin(false).SaveX(ctx)
	lastAuthConfig = nil
	if code := login(); code != http.StatusFound {
		t.Errorf("password login enabled: status = %d, want %d", code, http.StatusFound)
	}
}
