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
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/schema"
	"github.com/lbrictson/janus/ent/user"
	"github.com/markbates/goth"
)

// ---- Scheduling ----

func scheduledNext(t *testing.T, jobID int) (string, bool) {
	t.Helper()
	cronJobMapLock.Lock()
	entryID, ok := cronJobs[jobID]
	cronJobMapLock.Unlock()
	if !ok {
		return "", false
	}
	return cronService.Entry(entryID).Next.Format("15:04"), true
}

// A schedule that cannot be parsed used to leave the cron lock held forever
func TestAddCronJobWithBadScheduleDoesNotBlockScheduling(t *testing.T) {
	client := openTestDB(t, "cronlock")
	j := createTestJob(t, client, "unscheduled")
	t.Cleanup(func() { removeCronJob(j) })

	addCronJob(client, j) // the job has no schedule, so this fails
	within(t, 5*time.Second, "scheduling after a failed addCronJob", func() {
		j.CronSchedule = "0 3 * * *"
		addCronJob(client, j)
	})
	if next, ok := scheduledNext(t, j.ID); !ok || next != "03:00" {
		t.Errorf("next run = %q scheduled = %v, want 03:00", next, ok)
	}
}

func editJobSchedule(t *testing.T, client *ent.Client, j *ent.Job, userID int, form url.Values) {
	t.Helper()
	form.Set("name", j.Name)
	form.Set("script", j.Script)
	c, rec := formContext(echo.New(), "/projects/1/jobs/1/edit", form, userID)
	c.SetParamNames("project_id", "job_id")
	c.SetParamValues(strconv.Itoa(j.Edges.Project.ID), strconv.Itoa(j.ID))
	if err := formEditJob(client)(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("edit job status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
}

// Editing a job used to keep its old schedule running, and turning the schedule off did nothing
func TestEditJobAppliesScheduleChanges(t *testing.T) {
	client := openSeededTestDB(t, "editschedule")
	ctx := context.Background()
	admin := client.User.Query().Where(user.EmailEQ("admin@localhost")).OnlyX(ctx)
	j := client.Job.Query().WithProject().Where(job.NameEQ("job1")).OnlyX(ctx)
	t.Cleanup(func() { removeCronJob(j) })

	// The job starts without a schedule, which is the case that used to deadlock
	within(t, 5*time.Second, "enabling a schedule", func() {
		editJobSchedule(t, client, j, admin.ID, url.Values{"cron_schedule": {"0 3 * * *"}, "schedule_enabled": {"on"}})
	})
	if next, ok := scheduledNext(t, j.ID); !ok || next != "03:00" {
		t.Fatalf("after enabling: next run = %q scheduled = %v, want 03:00", next, ok)
	}

	editJobSchedule(t, client, j, admin.ID, url.Values{"cron_schedule": {"30 17 * * *"}, "schedule_enabled": {"on"}})
	if next, ok := scheduledNext(t, j.ID); !ok || next != "17:30" {
		t.Errorf("after changing the schedule: next run = %q scheduled = %v, want 17:30", next, ok)
	}

	editJobSchedule(t, client, j, admin.ID, url.Values{"cron_schedule": {"30 17 * * *"}})
	if next, ok := scheduledNext(t, j.ID); ok {
		t.Errorf("after disabling the schedule the job is still scheduled for %s", next)
	}
}

// ---- Job arguments form ----

// The sensitive flag used to be matched by a row counter that drifted once a row was removed
func TestParseJobArgumentsFormMatchesSensitiveByPosition(t *testing.T) {
	// What the form posts after the first of three argument rows was removed
	form := url.Values{
		"arg_names[]":          {"REGION", "TOKEN"},
		"arg_types[]":          {"string", "string"},
		"arg_defaults[]":       {"us-east-1", ""},
		"arg_allowed_values[]": {"us-east-1, eu-west-1", ""},
		"arg_sensitive[]":      {"false", "true"},
	}
	args, missingDefault, err := parseJobArgumentsForm(form)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 {
		t.Fatalf("got %d arguments, want 2", len(args))
	}
	if args[0].Sensitive || !args[1].Sensitive {
		t.Errorf("sensitive flags = %v, %v; want false, true", args[0].Sensitive, args[1].Sensitive)
	}
	if got := args[0].AllowedValues; len(got) != 2 || got[1] != "eu-west-1" {
		t.Errorf("allowed values = %v, want them split and trimmed", got)
	}
	if !missingDefault {
		t.Errorf("TOKEN has no default value, which should be reported")
	}
}

func TestParseJobArgumentsFormToleratesMissingFields(t *testing.T) {
	args, _, err := parseJobArgumentsForm(url.Values{"arg_names[]": {"ONLY_A_NAME"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 1 || args[0].Type != "string" || args[0].Sensitive {
		t.Errorf("args = %+v, want one plain string argument", args)
	}
}

// Argument values saved on a job are written into the edit page's markup, so the page has to escape them
func TestEditJobPageRenders(t *testing.T) {
	client := openSeededTestDB(t, "editjobpage")
	ctx := context.Background()
	admin := client.User.Query().Where(user.EmailEQ("admin@localhost")).OnlyX(ctx)
	j := client.Job.Query().WithProject().Where(job.NameEQ("job1")).OnlyX(ctx)
	client.Job.UpdateOne(j).SetArguments([]schema.JobArgument{{Name: `"><img src=x onerror=alert(1)>`, Type: "string", Sensitive: true}}).SaveX(ctx)

	e := echo.New()
	registerRenderer(e, Config{})
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	c.Set("userID", admin.ID)
	c.SetParamNames("project_id", "job_id")
	c.SetParamValues(strconv.Itoa(j.Edges.Project.ID), strconv.Itoa(j.ID))
	if err := renderEditJobPage(client)(c); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(body, "<img src=x") {
		t.Errorf("argument name is written into the page unescaped")
	}
	if !strings.Contains(body, "escapeHTML(existingArg") {
		t.Errorf("edit page no longer escapes saved argument values before inserting them")
	}
}

// ---- Sessions ----

func sessionCookieFor(t *testing.T, store sessions.Store, userID int, role string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s, err := store.New(req, sessionName)
	if err != nil {
		t.Fatal(err)
	}
	s.Values["userID"] = userID
	s.Values["globalRole"] = role
	if err := s.Save(req, rec); err != nil {
		t.Fatal(err)
	}
	return rec.Result().Cookies()[0]
}

// A session cookie used to stay good for three days whatever happened to its user
func TestSessionFollowsTheUserInTheDatabase(t *testing.T) {
	client := openSeededTestDB(t, "sessionuser")
	ctx := context.Background()
	admin := client.User.Query().Where(user.EmailEQ("admin@localhost")).OnlyX(ctx)

	store := sessions.NewCookieStore([]byte("test-session-key"))
	e := echo.New()
	registerRenderer(e, Config{})
	e.Use(session.Middleware(store))
	e.GET("/", renderDashboard(client), middlewareMustBeLoggedIn(client))
	e.GET("/admin-only", func(c echo.Context) error { return c.String(http.StatusOK, "ok") }, middlewareMustBeLoggedIn(client), middlewareAdminRequired)
	cookie := sessionCookieFor(t, store, admin.ID, "admin")
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	if rec := get("/admin-only"); rec.Code != http.StatusOK {
		t.Fatalf("admin: status = %d, want 200", rec.Code)
	}
	if rec := get("/"); rec.Code != http.StatusOK {
		t.Fatalf("dashboard: status = %d, want 200", rec.Code)
	}

	client.User.UpdateOne(admin).SetAdmin(false).ExecX(ctx)
	if rec := get("/admin-only"); rec.Code != http.StatusForbidden {
		t.Errorf("after demotion: status = %d, want 403", rec.Code)
	}

	client.User.DeleteOne(admin).ExecX(ctx)
	// The dashboard used to crash the whole server for a deleted user
	for _, path := range []string{"/", "/admin-only"} {
		rec := get(path)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
			t.Errorf("after deletion: GET %s status = %d location = %q, want a redirect to /login", path, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// ---- Users ----

// Sign-in looks emails up lower-cased, so a user saved with capitals could never sign in
func TestCreateUserStoresEmailLowerCased(t *testing.T) {
	client := openSeededTestDB(t, "createuser")
	e := echo.New()
	registerRenderer(e, Config{})
	c, rec := formContext(e, "/users/new", url.Values{"email": {"  Bob@Example.com "}, "password": {"a-long-enough-password"}, "role": {"user"}}, 1)
	if err := formCreateNewUser(client)(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	if n := client.User.Query().Where(user.EmailEQ("bob@example.com")).CountX(context.Background()); n != 1 {
		t.Errorf("found %d users with the lower-cased email, want 1", n)
	}
}

// bcrypt rejects more than 72 bytes, which used to surface as a server error
func TestPasswordLengthLimitMatchesBcrypt(t *testing.T) {
	longest := strings.Repeat("a", maxPasswordBytes)
	if err := validatePassword(longest); err != nil {
		t.Fatalf("validatePassword(%d characters) = %v, want nil", maxPasswordBytes, err)
	}
	if _, err := hashAndSaltPassword(longest); err != nil {
		t.Fatalf("hashAndSaltPassword(%d characters) = %v, want nil", maxPasswordBytes, err)
	}
	if err := validatePassword(longest + "a"); err == nil {
		t.Errorf("validatePassword(%d characters) = nil, want an error", maxPasswordBytes+1)
	}
}

// Saving access with a project missing from the form used to grant View on it and downgrade Edit
func TestUpdateUserPermissionsLeavesUnmentionedProjectsAlone(t *testing.T) {
	client := openSeededTestDB(t, "permissions")
	ctx := context.Background()
	u := client.User.Query().Where(user.EmailEQ("user@localhost")).OnlyX(ctx)
	before, _, err := getUserProjectPermissions(client, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	save := func(form url.Values) map[int]string {
		c, _ := formContext(echo.New(), "/users/1/permissions", form, 1)
		c.SetParamNames("id")
		c.SetParamValues(strconv.Itoa(u.ID))
		if err := formUpdateUserPermissions(client)(c); err != nil {
			t.Fatal(err)
		}
		after, _, err := getUserProjectPermissions(client, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		return after
	}

	after := save(url.Values{})
	for id, access := range before {
		if after[id] != access {
			t.Errorf("project %d access changed from %s to %s on an empty form", id, access, after[id])
		}
	}

	var editable, none int
	for id, access := range before {
		if access == "Edit" {
			editable = id
		} else if access == "None" {
			none = id
		}
	}
	after = save(url.Values{strconv.Itoa(editable): {"View"}, strconv.Itoa(none): {"Edit"}})
	if after[editable] != "View" || after[none] != "Edit" {
		t.Errorf("explicit changes were not applied: %v", after)
	}
}

// The edit user page lost its project list after a password reset or role change
func TestEditUserPageKeepsProjectsAfterRoleChange(t *testing.T) {
	client := openSeededTestDB(t, "roleedit")
	ctx := context.Background()
	u := client.User.Query().Where(user.EmailEQ("user@localhost")).OnlyX(ctx)
	e := echo.New()
	registerRenderer(e, Config{})
	c, rec := formContext(e, "/users/1/role", url.Values{"role": {"admin"}}, 1)
	c.SetParamNames("id")
	c.SetParamValues(strconv.Itoa(u.ID))
	if err := formAdminSetUserRole(client)(c); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "project1") || strings.Contains(body, "There are no projects yet") {
		t.Errorf("edit user page does not list the projects after a role change")
	}
	if !strings.Contains(body, `<option value="admin" selected>`) {
		t.Errorf("edit user page does not show the new role")
	}
}

// ---- Deleting things ----

func TestDeleteNotificationChannelRemovesItFromEveryJobList(t *testing.T) {
	client := openSeededTestDB(t, "deletechannel")
	ctx := context.Background()
	doomed := client.NotificationChannel.Create().SetName("doomed").SetType("slack").SaveX(ctx)
	kept := client.NotificationChannel.Create().SetName("kept").SetType("slack").SaveX(ctx)
	j := client.Job.Query().Where(job.NameEQ("job1")).OnlyX(ctx)
	both := []int{doomed.ID, kept.ID}
	client.Job.UpdateOne(j).SetNotifyOnStartChannelIds(both).SetNotifyOnSuccessChannelIds(both).SetNotifyOnFailureChannelIds(both).ExecX(ctx)

	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	c.SetParamNames("id")
	c.SetParamValues(strconv.Itoa(doomed.ID))
	if err := deleteNotificationChannel(client)(c); err != nil {
		t.Fatal(err)
	}
	j = client.Job.GetX(ctx, j.ID)
	for name, ids := range map[string][]int{"start": j.NotifyOnStartChannelIds, "success": j.NotifyOnSuccessChannelIds, "failure": j.NotifyOnFailureChannelIds} {
		if len(ids) != 1 || ids[0] != kept.ID {
			t.Errorf("%s channels = %v, want only %d", name, ids, kept.ID)
		}
	}
}

func TestDeleteProjectRemovesSchedulesWebhooksAndSecrets(t *testing.T) {
	client := openSeededTestDB(t, "deleteproject")
	ctx := context.Background()
	j := client.Job.Query().WithProject().Where(job.NameEQ("job1")).OnlyX(ctx)
	j = client.Job.UpdateOne(j).SetCronSchedule("0 3 * * *").SetScheduleEnabled(true).SaveX(ctx)
	addCronJob(client, j)
	t.Cleanup(func() { removeCronJob(j) })
	client.InboundWebhook.Create().SetKey("project-hook").SetCreatedBy("test").SetJob(j).SaveX(ctx)
	secretsBefore := client.Secret.Query().CountX(ctx)
	projectID := client.Job.Query().Where(job.IDEQ(j.ID)).QueryProject().OnlyIDX(ctx)

	if err := deleteProject(ctx, client, projectID); err != nil {
		t.Fatal(err)
	}
	if _, ok := scheduledNext(t, j.ID); ok {
		t.Errorf("the deleted project's job is still scheduled")
	}
	if n := client.InboundWebhook.Query().CountX(ctx); n != 0 {
		t.Errorf("%d webhooks left behind", n)
	}
	if n := client.Secret.Query().CountX(ctx); n != secretsBefore-2 {
		t.Errorf("%d secrets left, want %d", n, secretsBefore-2)
	}
}

// A webhook whose job had been deleted used to crash the webhooks page and the webhook itself
func TestWebhookWithoutAJobIsHandled(t *testing.T) {
	client := openSeededTestDB(t, "orphanwebhook")
	ctx := context.Background()
	// A webhook left over from before deleting a job cleaned its webhooks up
	client.InboundWebhook.Create().SetKey("orphan").SetCreatedBy("test").SaveX(ctx)

	e := echo.New()
	registerRenderer(e, Config{})
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/webhooks", nil), rec)
	if err := renderWebooksView(client, &Config{})(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Deleted job") {
		t.Errorf("webhooks page status = %d, want 200 listing the orphaned webhook", rec.Code)
	}

	rec = httptest.NewRecorder()
	c = e.NewContext(httptest.NewRequest(http.MethodGet, "/inbound-webhook/orphan", nil), rec)
	c.SetParamNames("key")
	c.SetParamValues("orphan")
	if err := handleIncomingJobWebhookTrigger(client, &Config{})(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("inbound webhook status = %d, want 404", rec.Code)
	}
}

func TestWebhookRejectsOversizedPayload(t *testing.T) {
	client := openSeededTestDB(t, "bigwebhook")
	ctx := context.Background()
	j := client.Job.Query().Where(job.NameEQ("job1")).OnlyX(ctx)
	client.InboundWebhook.Create().SetKey("big").SetCreatedBy("test").SetJob(j).SaveX(ctx)

	e := echo.New()
	rec := httptest.NewRecorder()
	body := strings.NewReader(strings.Repeat("x", maxWebhookPayloadBytes+1))
	c := e.NewContext(httptest.NewRequest(http.MethodPost, "/inbound-webhook/big", body), rec)
	c.SetParamNames("key")
	c.SetParamValues("big")
	if err := handleIncomingJobWebhookTrigger(client, &Config{})(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
	if n := client.JobHistory.Query().Where().CountX(ctx); n != 10 {
		t.Errorf("job history has %d runs, the oversized request should not have started one", n)
	}
}

// ---- Secrets ----

func TestAddSecretRequiresNameAndValue(t *testing.T) {
	client := openSeededTestDB(t, "addsecret")
	ctx := context.Background()
	p := client.Project.Query().FirstX(ctx)
	before := client.Secret.Query().CountX(ctx)
	e := echo.New()
	registerRenderer(e, Config{})
	for _, form := range []url.Values{
		{"name": {""}, "value": {"something"}},
		{"name": {"TOKEN"}, "value": {""}},
	} {
		c, rec := formContext(e, "/projects/1/secrets/new", form, 1)
		c.SetParamNames("id")
		c.SetParamValues(strconv.Itoa(p.ID))
		if err := formProjectAddSecret(client)(c); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("form %v: status = %d, want 400", form, rec.Code)
		}
	}
	if after := client.Secret.Query().CountX(ctx); after != before {
		t.Errorf("secret count went from %d to %d", before, after)
	}
}

// ---- Admin settings ----

// Zero or negative values used to be saved: zero days deletes all history, zero jobs stops every run
func TestAdminSettingsRejectNonPositiveNumbers(t *testing.T) {
	client := openSeededTestDB(t, "adminsettings")
	ctx := context.Background()
	e := echo.New()
	registerRenderer(e, Config{})
	post := func(handler echo.HandlerFunc, form url.Values) int {
		c, rec := formContext(e, "/admin", form, 1)
		if err := handler(c); err != nil {
			t.Fatal(err)
		}
		return rec.Code
	}

	for _, days := range []string{"0", "-5"} {
		if code := post(formAdminDataRetention(client), url.Values{"job_history_days": {days}}); code != http.StatusBadRequest {
			t.Errorf("retention of %s days: status = %d, want 400", days, code)
		}
	}
	if code := post(formJobSettings(client), url.Values{"default_timeout": {"60"}, "max_concurrent_jobs": {"0"}}); code != http.StatusBadRequest {
		t.Errorf("max concurrent jobs of 0: status = %d, want 400", code)
	}
	if code := post(formJobSettings(client), url.Values{"default_timeout": {"0"}, "max_concurrent_jobs": {"5"}}); code != http.StatusBadRequest {
		t.Errorf("default timeout of 0: status = %d, want 400", code)
	}
	if got := client.DataConfig.Query().OnlyX(ctx).DaysToKeep; got != 180 {
		t.Errorf("days to keep = %d, want it unchanged at 180", got)
	}
	if got := client.JobConfig.Query().OnlyX(ctx).MaxConcurrentJobs; got != 100 {
		t.Errorf("max concurrent jobs = %d, want it unchanged at 100", got)
	}
	if code := post(formAdminDataRetention(client), url.Values{"job_history_days": {"30"}}); code != http.StatusSeeOther {
		t.Errorf("retention of 30 days: status = %d, want %d", code, http.StatusSeeOther)
	}
}

// ---- Single sign-on ----

// Turning SSO off used to leave the provider registered, so the sign-in routes kept working
func TestDisablingSSOStopsSSOSignIn(t *testing.T) {
	client := openSeededTestDB(t, "ssotoggle")
	ctx := context.Background()
	t.Cleanup(goth.ClearProviders)
	authConfig := client.AuthConfig.Query().OnlyX(ctx)
	client.AuthConfig.UpdateOne(authConfig).SetEnableSSO(true).SetSSOProvider("google").SetSSOClientID("id").SetSSOClientSecret("secret").ExecX(ctx)
	lastAuthConfig = nil
	if err := wireSSOConnection(client, &Config{ServerURL: "http://localhost:8080"}); err != nil {
		t.Fatal(err)
	}
	if len(goth.GetProviders()) != 1 {
		t.Fatalf("%d providers registered while SSO is enabled, want 1", len(goth.GetProviders()))
	}

	client.AuthConfig.UpdateOne(authConfig).SetEnableSSO(false).ExecX(ctx)
	lastAuthConfig = nil
	if err := wireSSOConnection(client, &Config{ServerURL: "http://localhost:8080"}); err != nil {
		t.Fatal(err)
	}
	if len(goth.GetProviders()) != 0 {
		t.Errorf("%d providers still registered after SSO was disabled", len(goth.GetProviders()))
	}

	e := echo.New()
	registerRenderer(e, Config{})
	for name, handler := range map[string]echo.HandlerFunc{"start": startSSOAuth(client), "callback": completeSSOAuth(client)} {
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/auth/google", nil), rec)
		if err := handler(c); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with SSO disabled: status = %d, want 403", name, rec.Code)
		}
	}
}

func TestGoogleAllowedDomains(t *testing.T) {
	tests := []struct {
		allowed string
		email   string
		want    bool
	}{
		{"", "anyone@gmail.com", true},
		{"example.com", "jane@example.com", true},
		{"example.com", "Jane@EXAMPLE.com", true},
		{" Example.com , @example.org ", "jane@example.org", true},
		{"example.com", "jane@gmail.com", false},
		{"example.com", "jane@notexample.com", false},
		{"example.com", "jane@example.com.evil.net", false},
		{"example.com", "no-at-sign", false},
	}
	for _, tt := range tests {
		if got := isEmailDomainAllowed(tt.email, parseAllowedDomains(tt.allowed)); got != tt.want {
			t.Errorf("allowed %q, email %q: got %v, want %v", tt.allowed, tt.email, got, tt.want)
		}
	}
}
