package pkg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/enttest"
	"github.com/lbrictson/janus/ent/job"
	_ "github.com/mattn/go-sqlite3"
)

// openTestDB opens an in-memory database that every connection in the pool shares,
// so handlers that query from several goroutines all see the same data.
func openTestDB(t *testing.T, name string) *ent.Client {
	t.Helper()
	client := enttest.Open(t, "sqlite3", "file:"+name+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { client.Close() })
	return client
}

// openSeededTestDB is openTestDB with the standard test fixtures loaded
func openSeededTestDB(t *testing.T, name string) *ent.Client {
	t.Helper()
	client := openTestDB(t, name)
	if err := seedTestDatabase(client); err != nil {
		t.Fatal(err)
	}
	resetConfigCaches(t)
	return client
}

// resetConfigCaches clears the cached admin settings so each test reads its own database
func resetConfigCaches(t *testing.T) {
	t.Helper()
	clear := func() {
		lastAuthConfig = nil
		lastDataConfig = nil
		lastJobConfig = nil
		lastSMTPConfig = nil
	}
	clear()
	t.Cleanup(clear)
}

// createTestJob adds a job in its own project
func createTestJob(t *testing.T, client *ent.Client, name string) *ent.Job {
	t.Helper()
	ctx := context.Background()
	p := client.Project.Create().SetName("project-" + name).SetDescription("").SaveX(ctx)
	j := client.Job.Create().
		SetName(name).
		SetScript("#!/bin/bash\necho hello\n").
		SetTimeoutSeconds(30).
		SetLastEditTime(time.Now()).
		SetLastRunTime(time.Now()).
		SetNextCronRunTime(time.Now()).
		SetProject(p).
		SaveX(ctx)
	return client.Job.Query().WithProject().Where(job.IDEQ(j.ID)).OnlyX(ctx)
}

// formContext builds an echo context for a form POST made by userID
func formContext(e *echo.Echo, target string, form url.Values, userID int) (echo.Context, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set("userID", userID)
	return c, rec
}

// within fails the test if f has not returned after d
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}
