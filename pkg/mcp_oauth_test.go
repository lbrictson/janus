package pkg

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/sessions"
	"github.com/labstack/echo-contrib/session"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/audit"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/oauthclient"
	"github.com/lbrictson/janus/ent/oauthgrant"
	"github.com/lbrictson/janus/ent/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpTestEnv is a running Janus with the MCP and OAuth routes, reached over real HTTP the
// way an MCP client and a browser would reach it
type mcpTestEnv struct {
	t      *testing.T
	db     *ent.Client
	config Config
	store  *sessions.CookieStore
	http   *http.Client
}

func newMCPTestEnv(t *testing.T, name string) *mcpTestEnv {
	t.Helper()
	db := openSeededTestDB(t, name)
	t.Chdir(t.TempDir())
	store := sessions.NewCookieStore(db.AuthConfig.Query().OnlyX(context.Background()).SessionKey)
	e := echo.New()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	config := Config{ServerURL: srv.URL, BrandName: "Janus"}
	registerRenderer(e, config)
	e.Use(session.Middleware(store))
	e.GET("/login", loginPage(db, &config))
	e.POST("/login", loginForm(db, &config))
	registerMCPRoutes(e, db, &config)
	clientMetadataCacheLock.Lock()
	clientMetadataCache = map[string]clientMetadataCacheEntry{}
	clientMetadataCacheLock.Unlock()
	return &mcpTestEnv{
		t: t, db: db, config: config, store: store,
		// Redirects are what these tests look at, so they are never followed
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// sessionCookie is the cookie of a browser signed in as u
func (env *mcpTestEnv) sessionCookie(u *ent.User) *http.Cookie {
	env.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s, err := env.store.New(req, sessionName)
	if err != nil {
		env.t.Fatal(err)
	}
	s.Values["userID"] = u.ID
	if err := s.Save(req, rec); err != nil {
		env.t.Fatal(err)
	}
	return rec.Result().Cookies()[0]
}

// request makes one HTTP request and returns the response with its body read
func (env *mcpTestEnv) request(method string, path string, form url.Values, header http.Header, cookies ...*http.Cookie) (*http.Response, string) {
	env.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, env.config.ServerURL+path, body)
	if err != nil {
		env.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	for _, c := range cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := env.http.Do(req)
	if err != nil {
		env.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func (env *mcpTestEnv) json(method string, path string, payload string) (*http.Response, map[string]any) {
	env.t.Helper()
	req, _ := http.NewRequest(method, env.config.ServerURL+path, strings.NewReader(payload))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	resp, err := env.http.Do(req)
	if err != nil {
		env.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

const testRedirectURI = "http://127.0.0.1:7777/callback"
const testVerifier = "a-code-verifier-that-is-long-enough-to-be-valid-0123456789"

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// registerClient registers a client the way an MCP client does on first contact
func (env *mcpTestEnv) registerClient(name string) string {
	env.t.Helper()
	resp, body := env.json(http.MethodPost, "/oauth/register", `{"client_name": "`+name+`", "redirect_uris": ["`+testRedirectURI+`"]}`)
	if resp.StatusCode != http.StatusCreated {
		env.t.Fatalf("register client: status = %d body = %v", resp.StatusCode, body)
	}
	return body["client_id"].(string)
}

func (env *mcpTestEnv) authorizeParams(clientID string) url.Values {
	return url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {testRedirectURI},
		"state":                 {"client-state"},
		"code_challenge":        {pkceChallenge(testVerifier)},
		"code_challenge_method": {"S256"},
		"resource":              {env.config.ServerURL + "/mcp"},
	}
}

// approve answers the consent page as u and returns where the browser is sent
func (env *mcpTestEnv) approve(u *ent.User, params url.Values, decision string) (*http.Response, url.Values) {
	env.t.Helper()
	form := url.Values{"decision": {decision}}
	for k, v := range params {
		form[k] = v
	}
	resp, _ := env.request(http.MethodPost, "/oauth/authorize", form, http.Header{"Origin": {env.config.ServerURL}}, env.sessionCookie(u))
	location, _ := url.Parse(resp.Header.Get("Location"))
	if location == nil {
		return resp, url.Values{}
	}
	return resp, location.Query()
}

// connectApp takes u through approving a newly registered client and returns its tokens
func (env *mcpTestEnv) connectApp(u *ent.User, name string) (clientID string, tokens map[string]any) {
	env.t.Helper()
	clientID = env.registerClient(name)
	resp, answer := env.approve(u, env.authorizeParams(clientID), "allow")
	if resp.StatusCode != http.StatusFound || answer.Get("code") == "" {
		env.t.Fatalf("approve: status = %d location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	status, tokens := env.token(url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {answer.Get("code")}, "code_verifier": {testVerifier}, "redirect_uri": {testRedirectURI}})
	if status != http.StatusOK {
		env.t.Fatalf("token: status = %d body = %v", status, tokens)
	}
	return clientID, tokens
}

func (env *mcpTestEnv) token(form url.Values) (int, map[string]any) {
	env.t.Helper()
	resp, body := env.request(http.MethodPost, "/oauth/token", form, nil)
	out := map[string]any{}
	json.Unmarshal([]byte(body), &out)
	return resp.StatusCode, out
}

type headerTransport struct{ header http.Header }

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range h.header {
		req.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(req)
}

// mcpSession connects an MCP client that sends the given credentials
func (env *mcpTestEnv) mcpSession(header http.Header) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	env.t.Cleanup(cancel)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             env.config.ServerURL + "/mcp",
		HTTPClient:           &http.Client{Transport: headerTransport{header}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err == nil {
		env.t.Cleanup(func() { session.Close() })
	}
	return session, err
}

func (env *mcpTestEnv) mcpAs(u *ent.User) *mcp.ClientSession {
	env.t.Helper()
	if err := reloadAPIKeys(env.db); err != nil {
		env.t.Fatal(err)
	}
	session, err := env.mcpSession(http.Header{"X-Api-Key": {u.APIKey}})
	if err != nil {
		env.t.Fatalf("connect as %s: %v", u.Email, err)
	}
	return session
}

// callTool calls a tool and decodes its structured result into out. It returns the
// tool's error message when the tool reports one.
func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		if text == "" {
			text = "tool error without a message"
		}
		return text
	}
	if out != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: could not read result %s: %v", name, raw, err)
		}
	}
	return ""
}

// ---- Discovery ----

func TestMCPEndpointTellsClientsWhereToSignIn(t *testing.T) {
	env := newMCPTestEnv(t, "mcpdiscovery")
	base := env.config.ServerURL

	resp, _ := env.request(http.MethodPost, "/mcp", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("mcp without credentials: status = %d, want 401", resp.StatusCode)
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	if !strings.Contains(challenge, `resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`) || !strings.Contains(challenge, `scope="mcp"`) {
		t.Errorf("challenge = %q, want it to point at the resource metadata", challenge)
	}
	resp, _ = env.request(http.MethodPost, "/mcp", nil, http.Header{"Authorization": {"Bearer janus_at_made-up"}})
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("mcp with a made up token: status = %d challenge = %q, want 401 invalid_token", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		_, resource := env.json(http.MethodGet, path, "")
		servers, _ := resource["authorization_servers"].([]any)
		if resource["resource"] != base+"/mcp" || len(servers) != 1 || servers[0] != base {
			t.Errorf("%s = %v, want the mcp endpoint and this server as its authorization server", path, resource)
		}
	}
	_, server := env.json(http.MethodGet, "/.well-known/oauth-authorization-server", "")
	for field, want := range map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"client_id_metadata_document_supported": true,
	} {
		if server[field] != want {
			t.Errorf("authorization server metadata %s = %v, want %v", field, server[field], want)
		}
	}
	if methods, _ := server["code_challenge_methods_supported"].([]any); len(methods) != 1 || methods[0] != "S256" {
		t.Errorf("code_challenge_methods_supported = %v, want only S256", server["code_challenge_methods_supported"])
	}
}

// ---- The whole sign in ----

func TestOAuthSignInFromFirstContactToToolCall(t *testing.T) {
	env := newMCPTestEnv(t, "oauthflow")
	ctx := context.Background()
	hash, err := hashAndSaltPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	j := createTestJob(t, env.db, "greet")
	u := env.db.User.Create().SetEmail("agent-owner@example.com").SetEncryptedPassword(hash).SetAPIKey(generateLongString()).SaveX(ctx)
	env.db.ProjectUser.Create().SetProject(j.Edges.Project).SetUser(u).SetCanEdit(false).SaveX(ctx)

	clientID := env.registerClient("Test Agent")
	params := env.authorizeParams(clientID)

	// A browser arriving from the app has no session cookie with it. It is first reloaded
	// from one of our own pages, and only then sent to sign in.
	resp, body := env.request(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "_s=1") || strings.Contains(body, "Test Agent") {
		t.Fatalf("first visit: status = %d, want the reload page and nothing about the app", resp.StatusCode)
	}
	retry := url.Values{"_s": {"1"}}
	for k, v := range params {
		retry[k] = v
	}
	resp, _ = env.request(http.MethodGet, "/oauth/authorize?"+retry.Encode(), nil, nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login" {
		t.Fatalf("visit while signed out: status = %d location = %q, want a redirect to /login", resp.StatusCode, resp.Header.Get("Location"))
	}
	var returnCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == loginReturnCookie {
			returnCookie = c
		}
	}
	if returnCookie == nil {
		t.Fatal("no cookie remembering the authorization request")
	}

	// Signing in leads back to the authorization request, not to the dashboard
	resp, _ = env.request(http.MethodPost, "/login", url.Values{"email": {u.Email}, "password": {"correct-password"}}, nil, returnCookie)
	back := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(back, "/oauth/authorize?") || strings.Contains(back, "_s=") {
		t.Fatalf("after sign in: status = %d location = %q, want the authorization request", resp.StatusCode, back)
	}

	// The consent page names the app, the account and where the answer goes
	resp, body = env.request(http.MethodGet, back, nil, nil, env.sessionCookie(u))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("consent page: status = %d", resp.StatusCode)
	}
	for _, want := range []string{"Test Agent", u.Email, "127.0.0.1:7777", "cannot confirm who made it"} {
		if !strings.Contains(body, want) {
			t.Errorf("consent page does not mention %q", want)
		}
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("consent page can be framed")
	}

	resp, answer := env.approve(u, params, "allow")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), testRedirectURI+"?") {
		t.Fatalf("approve: status = %d location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if answer.Get("state") != "client-state" || answer.Get("iss") != env.config.ServerURL || answer.Get("code") == "" {
		t.Fatalf("answer = %v, want a code with the client's state and this server as issuer", answer)
	}
	code := answer.Get("code")
	if stored := env.db.OauthCode.Query().OnlyX(ctx); stored.CodeHash == code || stored.CodeHash != hashOAuthSecret(code) {
		t.Errorf("the code is not stored as a hash")
	}

	exchange := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code}, "code_verifier": {testVerifier}, "redirect_uri": {testRedirectURI}, "resource": {env.config.ServerURL + "/mcp"}}
	status, tokens := env.token(exchange)
	if status != http.StatusOK || tokens["token_type"] != "Bearer" || tokens["scope"] != "mcp" || tokens["expires_in"] != float64(3600) {
		t.Fatalf("token: status = %d body = %v", status, tokens)
	}
	access, _ := tokens["access_token"].(string)
	refresh, _ := tokens["refresh_token"].(string)
	// A code works once
	if status, body := env.token(exchange); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("second exchange of the code: status = %d body = %v, want invalid_grant", status, body)
	}
	grant := env.db.OauthGrant.Query().OnlyX(ctx)
	if grant.AccessTokenHash != hashOAuthSecret(access) || grant.RefreshTokenHash != hashOAuthSecret(refresh) || grant.ClientName != "Test Agent" {
		t.Errorf("grant does not hold the hashes of the issued tokens")
	}

	// The token works on the MCP endpoint, as the user who approved it
	session, err := env.mcpSession(http.Header{"Authorization": {"Bearer " + access}})
	if err != nil {
		t.Fatalf("connect with the access token: %v", err)
	}
	var projects mcpListProjectsOutput
	if msg := callTool(t, session, "list_projects", nil, &projects); msg != "" {
		t.Fatal(msg)
	}
	if len(projects.Projects) != 1 || projects.Projects[0].ID != j.Edges.Project.ID || projects.Projects[0].CanEdit {
		t.Errorf("projects = %+v, want the one project the user is a member of, without edit", projects.Projects)
	}
	var run mcpRun
	if msg := callTool(t, session, "run_job", map[string]any{"job_id": j.ID}, &run); msg != "" {
		t.Fatal(msg)
	}
	if run.Status != "success" || run.Output == nil || *run.Output != "hello" || run.Trigger != triggerMCP || run.TriggeredBy != u.Email {
		t.Errorf("run = %+v, want a finished run with its output, started by the user through MCP", run)
	}
	entry := env.db.Audit.Query().Where(audit.ActionEQ("job.run")).OnlyX(ctx)
	if entry.Source != "mcp" || entry.ActorEmail != u.Email || !strings.Contains(entry.Details, "Through Test Agent") {
		t.Errorf("audit entry = %+v, want the user, through the app, via mcp", entry)
	}
	if connected := env.db.Audit.Query().Where(audit.ActionEQ("oauth.connect")).OnlyX(ctx); connected.ActorEmail != u.Email || connected.TargetName != "Test Agent" {
		t.Errorf("connecting the app was not recorded: %+v", connected)
	}

	// Refreshing replaces both tokens, the old ones stop working
	status, refreshed := env.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refresh}})
	if status != http.StatusOK || refreshed["access_token"] == access || refreshed["refresh_token"] == refresh {
		t.Fatalf("refresh: status = %d body = %v, want a new pair of tokens", status, refreshed)
	}
	if resp, _ := env.request(http.MethodPost, "/mcp", nil, http.Header{"Authorization": {"Bearer " + access}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("replaced access token: status = %d, want 401", resp.StatusCode)
	}
	newAccess, _ := refreshed["access_token"].(string)
	if _, err := env.mcpSession(http.Header{"Authorization": {"Bearer " + newAccess}}); err != nil {
		t.Errorf("new access token does not work: %v", err)
	}

	// A refresh token turning up a second time means it was copied: the app is disconnected
	if status, body := env.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refresh}}); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("reused refresh token: status = %d body = %v, want invalid_grant", status, body)
	}
	if n := env.db.OauthGrant.Query().CountX(ctx); n != 0 {
		t.Errorf("%d grants left after a refresh token was reused, want 0", n)
	}
	if resp, _ := env.request(http.MethodPost, "/mcp", nil, http.Header{"Authorization": {"Bearer " + newAccess}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("access token of a revoked grant: status = %d, want 401", resp.StatusCode)
	}
}

// ---- What the authorization endpoint refuses ----

func TestOAuthAuthorizationRequestsThatAreRefused(t *testing.T) {
	env := newMCPTestEnv(t, "oauthrefuse")
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "owner@example.com", j.Edges.Project, "View")
	clientID := env.registerClient("Test Agent")
	with := func(change func(url.Values)) url.Values {
		params := env.authorizeParams(clientID)
		change(params)
		return params
	}

	// Without a client and return address that check out the problem is shown to the person,
	// the browser is never sent anywhere
	for name, params := range map[string]url.Values{
		"unknown client":             with(func(p url.Values) { p.Set("client_id", "janus_client_nobody") }),
		"unregistered return":        with(func(p url.Values) { p.Set("redirect_uri", "https://evil.example.com/callback") }),
		"return on another path":     with(func(p url.Values) { p.Set("redirect_uri", "http://127.0.0.1:7777/elsewhere") }),
		"return on another loopback": with(func(p url.Values) { p.Set("redirect_uri", "http://localhost:7777/callback") }),
	} {
		resp, _ := env.request(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil, nil, env.sessionCookie(u))
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Errorf("%s: status = %d location = %q, want an error page", name, resp.StatusCode, resp.Header.Get("Location"))
		}
		if resp, _ := env.approve(u, params, "allow"); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s, approving anyway: status = %d, want an error page", name, resp.StatusCode)
		}
	}

	// A desktop client may listen on any port of the user's own machine
	anyPort := with(func(p url.Values) { p.Set("redirect_uri", "http://127.0.0.1:49152/callback") })
	if resp, body := env.request(http.MethodGet, "/oauth/authorize?"+anyPort.Encode(), nil, nil, env.sessionCookie(u)); resp.StatusCode != http.StatusOK || !strings.Contains(body, "127.0.0.1:49152") {
		t.Errorf("loopback return on another port: status = %d, want the consent page", resp.StatusCode)
	}

	// Once the client checks out, problems are reported back to it
	for name, tc := range map[string]struct {
		params url.Values
		want   string
	}{
		"no pkce challenge":        {with(func(p url.Values) { p.Del("code_challenge") }), "invalid_request"},
		"plain pkce":               {with(func(p url.Values) { p.Set("code_challenge_method", "plain") }), "invalid_request"},
		"implicit flow":            {with(func(p url.Values) { p.Set("response_type", "token") }), "unsupported_response_type"},
		"token for something else": {with(func(p url.Values) { p.Set("resource", "https://other.example.com/mcp") }), "invalid_target"},
	} {
		resp, _ := env.request(http.MethodGet, "/oauth/authorize?"+tc.params.Encode(), nil, nil, env.sessionCookie(u))
		location, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != http.StatusFound || location.Query().Get("error") != tc.want || location.Query().Get("state") != "client-state" {
			t.Errorf("%s: status = %d location = %q, want error=%s sent to the client", name, resp.StatusCode, resp.Header.Get("Location"), tc.want)
		}
		if _, answer := env.approve(u, tc.params, "allow"); answer.Get("code") != "" || answer.Get("error") != tc.want {
			t.Errorf("%s, approving anyway: answer = %v, want error=%s and no code", name, answer, tc.want)
		}
	}

	params := env.authorizeParams(clientID)
	if _, answer := env.approve(u, params, "deny"); answer.Get("error") != "access_denied" || answer.Get("code") != "" {
		t.Errorf("cancel: answer = %v, want access_denied", answer)
	}

	// The approval has to come from the consent page, with the person signed in
	form := url.Values{"decision": {"allow"}}
	for k, v := range params {
		form[k] = v
	}
	if resp, _ := env.request(http.MethodPost, "/oauth/authorize", form, http.Header{"Origin": {"https://evil.example.com"}, "Sec-Fetch-Site": {"cross-site"}}, env.sessionCookie(u)); resp.StatusCode != http.StatusForbidden {
		t.Errorf("approval posted from another site: status = %d, want 403", resp.StatusCode)
	}
	if resp, _ := env.request(http.MethodPost, "/oauth/authorize", form, http.Header{"Origin": {env.config.ServerURL}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("approval without a session: status = %d, want 401", resp.StatusCode)
	}
	if n := env.db.OauthCode.Query().CountX(context.Background()); n != 0 {
		t.Errorf("%d codes were issued by refused requests, want 0", n)
	}
}

func TestOAuthTokenRequestsThatAreRefused(t *testing.T) {
	env := newMCPTestEnv(t, "oauthtokenrefuse")
	ctx := context.Background()
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "owner@example.com", j.Edges.Project, "View")
	clientID := env.registerClient("Test Agent")
	other := env.registerClient("Other Agent")
	newCode := func() string {
		_, answer := env.approve(u, env.authorizeParams(clientID), "allow")
		if answer.Get("code") == "" {
			t.Fatal("no code issued")
		}
		return answer.Get("code")
	}
	exchange := func(code string, change func(url.Values)) (int, map[string]any) {
		form := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code}, "code_verifier": {testVerifier}, "redirect_uri": {testRedirectURI}}
		change(form)
		return env.token(form)
	}
	for name, change := range map[string]func(url.Values){
		"wrong verifier":     func(f url.Values) { f.Set("code_verifier", strings.Repeat("x", 50)) },
		"another client":     func(f url.Values) { f.Set("client_id", other) },
		"another return":     func(f url.Values) { f.Set("redirect_uri", "http://127.0.0.1:7777/other") },
		"another resource":   func(f url.Values) { f.Set("resource", "https://other.example.com/mcp") },
		"no verifier at all": func(f url.Values) { f.Del("code_verifier") },
	} {
		code := newCode()
		status, body := exchange(code, change)
		if status != http.StatusBadRequest || body["access_token"] != nil {
			t.Errorf("%s: status = %d body = %v, want a refusal", name, status, body)
		}
		if name == "no verifier at all" {
			continue // refused before the code is looked at
		}
		// A failed attempt uses the code up, a thief does not get a second guess
		if status, _ := exchange(code, func(url.Values) {}); status != http.StatusBadRequest {
			t.Errorf("%s: the code still worked after a failed attempt", name)
		}
	}

	code := newCode()
	env.db.OauthCode.Update().SetExpiresAt(time.Now().Add(-time.Second)).ExecX(ctx)
	if status, body := exchange(code, func(url.Values) {}); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("expired code: status = %d body = %v, want invalid_grant", status, body)
	}

	_, tokens := exchange(newCode(), func(url.Values) {})
	refresh, _ := tokens["refresh_token"].(string)
	if status, _ := env.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {other}, "refresh_token": {refresh}}); status != http.StatusBadRequest {
		t.Errorf("refresh by another client: status = %d, want 400", status)
	}
	env.db.OauthGrant.Update().SetRefreshExpiresAt(time.Now().Add(-time.Second)).ExecX(ctx)
	if status, body := env.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refresh}}); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("expired refresh token: status = %d body = %v, want invalid_grant", status, body)
	}
	if status, body := env.token(url.Values{"grant_type": {"password"}}); status != http.StatusBadRequest || body["error"] != "unsupported_grant_type" {
		t.Errorf("password grant: status = %d body = %v, want unsupported_grant_type", status, body)
	}

	// An expired access token is refused even though its grant still exists
	_, live := env.connectApp(u, "Third Agent")
	env.db.OauthGrant.Update().Where(oauthgrant.ClientNameEQ("Third Agent")).SetAccessExpiresAt(time.Now().Add(-time.Second)).ExecX(ctx)
	if resp, _ := env.request(http.MethodPost, "/mcp", nil, http.Header{"Authorization": {"Bearer " + live["access_token"].(string)}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expired access token: status = %d, want 401", resp.StatusCode)
	}
}

func TestOAuthClientRegistrationChecksReturnAddresses(t *testing.T) {
	env := newMCPTestEnv(t, "oauthregister")
	for name, payload := range map[string]string{
		"no return address":     `{"client_name": "x"}`,
		"plain http elsewhere":  `{"redirect_uris": ["http://example.com/callback"]}`,
		"a javascript address":  `{"redirect_uris": ["javascript:alert(1)"]}`,
		"an app's own scheme":   `{"redirect_uris": ["myapp://callback"]}`,
		"address with fragment": `{"redirect_uris": ["https://example.com/callback#x"]}`,
		"not json":              `client_name=x`,
	} {
		resp, body := env.json(http.MethodPost, "/oauth/register", payload)
		if resp.StatusCode != http.StatusBadRequest || body["client_id"] != nil {
			t.Errorf("%s: status = %d body = %v, want a refusal", name, resp.StatusCode, body)
		}
	}
	resp, body := env.json(http.MethodPost, "/oauth/register", `{"redirect_uris": ["https://app.example.com/callback", "http://localhost/callback"], "token_endpoint_auth_method": "client_secret_basic"}`)
	if resp.StatusCode != http.StatusCreated || body["token_endpoint_auth_method"] != "none" || body["client_secret"] != nil || body["client_name"] != "MCP client" {
		t.Errorf("registration: status = %d body = %v, want a public client without a secret", resp.StatusCode, body)
	}
}

func TestOAuthClientRegistrationMakesRoomAtTheLimit(t *testing.T) {
	env := newMCPTestEnv(t, "oauthregisterlimit")
	ctx := context.Background()
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "owner@example.com", j.Edges.Project, "View")
	original := oauthMaxClients
	oauthMaxClients = 2
	t.Cleanup(func() { oauthMaxClients = original })

	connected, _ := env.connectApp(u, "Connected")
	env.registerClient("Abandoned")
	// At the limit: the client nobody connected gives way, the connected one stays
	env.registerClient("Newcomer")
	names := map[string]bool{}
	for _, c := range env.db.OauthClient.Query().AllX(ctx) {
		names[c.Name] = true
	}
	if len(names) != 2 || !names["Connected"] || !names["Newcomer"] {
		t.Errorf("clients = %v, want the connected one and the newcomer", names)
	}
	// With every client connected there is nothing to remove
	_, answer := env.approve(u, func() url.Values {
		p := env.authorizeParams(env.db.OauthClient.Query().Where(oauthclient.NameEQ("Newcomer")).OnlyX(ctx).ClientID)
		return p
	}(), "allow")
	if status, _ := env.token(url.Values{"grant_type": {"authorization_code"}, "client_id": {env.db.OauthClient.Query().Where(oauthclient.NameEQ("Newcomer")).OnlyX(ctx).ClientID}, "code": {answer.Get("code")}, "code_verifier": {testVerifier}}); status != http.StatusOK {
		t.Fatalf("connecting the newcomer: status = %d", status)
	}
	resp, body := env.json(http.MethodPost, "/oauth/register", `{"redirect_uris": ["`+testRedirectURI+`"]}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("registering with every client connected: status = %d body = %v, want 503", resp.StatusCode, body)
	}
	if !env.db.OauthClient.Query().Where(oauthclient.ClientIDEQ(connected)).ExistX(ctx) {
		t.Errorf("a connected client was removed")
	}
}

// ---- Clients named by a metadata document ----

func TestOAuthClientNamedByItsMetadataDocument(t *testing.T) {
	env := newMCPTestEnv(t, "oauthcimd")
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "owner@example.com", j.Edges.Project, "View")

	var documents *httptest.Server
	documents = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/client.json":
			json.NewEncoder(w).Encode(map[string]any{"client_id": documents.URL + "/client.json", "client_name": "Published Agent", "redirect_uris": []string{"http://127.0.0.1/callback"}})
		case "/impostor.json":
			json.NewEncoder(w).Encode(map[string]any{"client_id": "https://someone-else.example.com/client.json", "client_name": "Impostor", "redirect_uris": []string{"http://127.0.0.1/callback"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer documents.Close()

	// As shipped, Janus will not fetch a document from inside its own network
	if _, err := fetchClientMetadata(context.Background(), documents.URL+"/client.json"); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("fetching a document from a loopback address: err = %v, want a refusal", err)
	}
	original := clientMetadataHTTPClient
	clientMetadataHTTPClient = documents.Client()
	clientMetadataCache = map[string]clientMetadataCacheEntry{}
	t.Cleanup(func() { clientMetadataHTTPClient = original })

	clientID := documents.URL + "/client.json"
	params := env.authorizeParams(clientID)
	params.Set("redirect_uri", "http://127.0.0.1:50123/callback")
	documentHost := strings.TrimPrefix(documents.URL, "https://")
	resp, body := env.request(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil, nil, env.sessionCookie(u))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Published Agent") || !strings.Contains(body, "published at <strong>"+documentHost) {
		t.Fatalf("consent page for a metadata document client: status = %d, want it named with where it is published", resp.StatusCode)
	}
	_, answer := env.approve(u, params, "allow")
	status, tokens := env.token(url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {answer.Get("code")}, "code_verifier": {testVerifier}})
	if status != http.StatusOK || tokens["access_token"] == nil {
		t.Fatalf("token for a metadata document client: status = %d body = %v", status, tokens)
	}

	// A document that claims to be another client is not believed
	impostor := env.authorizeParams(documents.URL + "/impostor.json")
	impostor.Set("redirect_uri", "http://127.0.0.1:50123/callback")
	if resp, _ := env.request(http.MethodGet, "/oauth/authorize?"+impostor.Encode(), nil, nil, env.sessionCookie(u)); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("impostor document: status = %d, want an error page", resp.StatusCode)
	}
	missing := env.authorizeParams(documents.URL + "/missing.json")
	if resp, _ := env.request(http.MethodGet, "/oauth/authorize?"+missing.Encode(), nil, nil, env.sessionCookie(u)); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing document: status = %d, want an error page", resp.StatusCode)
	}
}

func TestOAuthAddressAndRedirectRules(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.216.34":          true,
		"2606:2800:220:1::1":     true,
		"127.0.0.1":              false,
		"10.1.2.3":               false,
		"172.16.0.1":             false,
		"192.168.1.1":            false,
		"169.254.169.254":        false, // cloud metadata service
		"100.64.0.1":             false,
		"0.0.0.0":                false,
		"::1":                    false,
		"fd00::1":                false,
		"fe80::1":                false,
		"::ffff:10.0.0.1":        false,
		"64:ff9b::a00:1":         false,
		"::ffff:169.254.169.254": false,
	} {
		if got := isPublicAddress(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isPublicAddress(%s) = %v, want %v", addr, got, want)
		}
	}
	for id, want := range map[string]bool{
		"https://app.example.com/client.json": true,
		"https://app.example.com/":            false,
		"https://app.example.com":             false,
		"http://app.example.com/client.json":  false,
		"https://user@app.example.com/c.json": false,
		"https://app.example.com/c.json#frag": false,
		"janus_client_abc":                    false,
	} {
		if got := isClientMetadataURL(id); got != want {
			t.Errorf("isClientMetadataURL(%q) = %v, want %v", id, got, want)
		}
	}
	registered := []string{"https://app.example.com/callback", "http://127.0.0.1/callback"}
	for requested, want := range map[string]bool{
		"https://app.example.com/callback":       true,
		"https://app.example.com/callback?x=1":   false,
		"https://app.example.com/callback/more":  false,
		"https://app.example.com:8443/callback":  false,
		"http://127.0.0.1:9000/callback":         true,
		"http://127.0.0.1:9000/other":            false,
		"http://localhost:9000/callback":         false,
		"http://127.0.0.1.evil.example/callback": false,
		"":                                       false,
	} {
		if got := redirectURIAllowed(registered, requested); got != want {
			t.Errorf("redirectURIAllowed(%q) = %v, want %v", requested, got, want)
		}
	}
	if verifyPKCE(testVerifier, pkceChallenge(testVerifier)) != true || verifyPKCE(testVerifier+"x", pkceChallenge(testVerifier)) || verifyPKCE("short", pkceChallenge("short")) {
		t.Errorf("verifyPKCE accepts or refuses the wrong verifiers")
	}
}

// ---- Connected apps ----

func TestConnectedAppsCanBeSeenAndDisconnectedByTheirOwner(t *testing.T) {
	env := newMCPTestEnv(t, "connectedapps")
	ctx := context.Background()
	j := createTestJob(t, env.db, "any")
	owner := createTestUser(t, env.db, "owner@example.com", j.Edges.Project, "View")
	someoneElse := createTestUser(t, env.db, "else@example.com", j.Edges.Project, "View")
	_, tokens := env.connectApp(owner, "Owner Agent")
	access := tokens["access_token"].(string)
	env.connectApp(someoneElse, "Their Agent")
	grant := env.db.OauthGrant.Query().Where(oauthgrant.ClientNameEQ("Owner Agent")).OnlyX(ctx)

	resp, body := env.request(http.MethodGet, "/profile/connected-apps", nil, nil, env.sessionCookie(owner))
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Owner Agent") || strings.Contains(body, "Their Agent") || !strings.Contains(body, env.config.ServerURL+"/mcp") {
		t.Fatalf("connected apps page: status = %d, want the owner's app only and the MCP address", resp.StatusCode)
	}
	path := "/profile/connected-apps/" + strconv.Itoa(grant.ID) + "/disconnect"
	if resp, _ := env.request(http.MethodPost, path, url.Values{}, nil, env.sessionCookie(someoneElse)); resp.StatusCode != http.StatusNotFound {
		t.Errorf("disconnecting somebody else's app: status = %d, want 404", resp.StatusCode)
	}
	if _, err := env.mcpSession(http.Header{"Authorization": {"Bearer " + access}}); err != nil {
		t.Fatalf("app stopped working before its owner disconnected it: %v", err)
	}
	if resp, body := env.request(http.MethodPost, path, url.Values{}, nil, env.sessionCookie(owner)); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Disconnected Owner Agent") {
		t.Errorf("disconnect: status = %d, want the page with a confirmation", resp.StatusCode)
	}
	if resp, _ := env.request(http.MethodPost, "/mcp", nil, http.Header{"Authorization": {"Bearer " + access}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("disconnected app's token: status = %d, want 401", resp.StatusCode)
	}
	if env.db.Audit.Query().Where(audit.ActionEQ("oauth.disconnect")).CountX(ctx) != 1 {
		t.Errorf("disconnecting was not recorded once in the audit log")
	}

	// Deleting a user takes their connected apps with them
	env.db.User.DeleteOne(someoneElse).ExecX(ctx)
	if n := env.db.OauthGrant.Query().CountX(ctx); n != 0 {
		t.Errorf("%d grants left after their users were deleted or disconnected, want 0", n)
	}
}

func TestOAuthCleanerRemovesWhatHasExpired(t *testing.T) {
	env := newMCPTestEnv(t, "oauthcleaner")
	ctx := context.Background()
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "owner@example.com", j.Edges.Project, "View")
	usedClient, _ := env.connectApp(u, "In Use")
	env.connectApp(u, "Expired")
	env.registerClient("Never Used")
	env.registerClient("Just Registered")
	env.approve(u, env.authorizeParams(usedClient), "allow") // a code nobody exchanges

	long := time.Now().Add(-oauthUnusedClientLifetime - time.Hour)
	env.db.OauthCode.Update().SetExpiresAt(time.Now().Add(-time.Minute)).ExecX(ctx)
	env.db.OauthGrant.Update().Where(oauthgrant.ClientNameEQ("Expired")).SetRefreshExpiresAt(time.Now().Add(-time.Minute)).ExecX(ctx)
	for _, c := range env.db.OauthClient.Query().AllX(ctx) {
		if c.Name != "Just Registered" {
			env.db.OauthClient.UpdateOne(c).SetLastUsedAt(long).ExecX(ctx)
		}
	}
	if err := cleanOAuthRecords(ctx, env.db); err != nil {
		t.Fatal(err)
	}
	if n := env.db.OauthCode.Query().CountX(ctx); n != 0 {
		t.Errorf("%d expired codes left, want 0", n)
	}
	if g := env.db.OauthGrant.Query().AllX(ctx); len(g) != 1 || g[0].ClientName != "In Use" {
		t.Errorf("grants left = %v, want only the one still in use", g)
	}
	names := map[string]bool{}
	for _, c := range env.db.OauthClient.Query().AllX(ctx) {
		names[c.Name] = true
	}
	if len(names) != 2 || !names["In Use"] || !names["Just Registered"] {
		t.Errorf("clients left = %v, want the one with a grant and the one registered recently", names)
	}
}

// ---- The tools ----

func TestMCPToolsFollowProjectPermissions(t *testing.T) {
	env := newMCPTestEnv(t, "mcptools")
	ctx := context.Background()
	j := createTestJob(t, env.db, "greet")
	env.db.Job.UpdateOne(j).
		SetDescription("Says hello").
		SetScript("#!/bin/bash\necho \"hello $JANUS_ARG_NAME\"\n").
		SetArguments([]schema.JobArgument{{Name: "NAME", Type: "string", DefaultValue: "world"}}).
		ExecX(ctx)
	hidden := createTestJob(t, env.db, "hidden")
	member := createTestUser(t, env.db, "member@example.com", j.Edges.Project, "View")
	editor := createTestUser(t, env.db, "editor@example.com", j.Edges.Project, "Edit")
	outsider := createTestUser(t, env.db, "outsider@example.com", j.Edges.Project, "")
	projectID := j.Edges.Project.ID

	asMember := env.mcpAs(member)
	tools, err := asMember.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tool := range tools.Tools {
		got[tool.Name] = true
		if tool.Description == "" || tool.InputSchema == nil {
			t.Errorf("tool %s has no description or input schema", tool.Name)
		}
	}
	for _, want := range []string{"list_projects", "list_jobs", "get_job", "run_job", "get_run", "list_runs", "cancel_run", "create_job", "update_job", "delete_job"} {
		if !got[want] {
			t.Errorf("tool %s is missing", want)
		}
	}
	if len(got) != 10 {
		t.Errorf("%d tools, want 10: %v", len(got), got)
	}

	// A member sees and runs jobs, and reads nothing of the script
	var jobs mcpListJobsOutput
	if msg := callTool(t, asMember, "list_jobs", map[string]any{"project_id": projectID}, &jobs); msg != "" {
		t.Fatal(msg)
	}
	if len(jobs.Jobs) != 1 || jobs.Jobs[0].ID != j.ID || jobs.Jobs[0].Description != "Says hello" || len(jobs.Jobs[0].Arguments) != 1 || jobs.Jobs[0].Script != nil {
		t.Errorf("jobs = %+v, want the one job with its argument and no script", jobs.Jobs)
	}
	var seen mcpJob
	if msg := callTool(t, asMember, "get_job", map[string]any{"job_id": j.ID}, &seen); msg != "" || seen.Script != nil || seen.Name != "greet" {
		t.Errorf("get_job as a member: %q %+v, want the job without its script", msg, seen)
	}
	var run mcpRun
	if msg := callTool(t, asMember, "run_job", map[string]any{"job_id": j.ID, "arguments": map[string]any{"NAME": "team"}}, &run); msg != "" {
		t.Fatal(msg)
	}
	if run.Status != "success" || run.Output == nil || *run.Output != "hello team" || len(run.Parameters) != 1 || run.Parameters[0].Value != "team" {
		t.Errorf("run = %+v, want success with the argument applied", run)
	}
	var again mcpRun
	if msg := callTool(t, asMember, "get_run", map[string]any{"run_id": run.ID}, &again); msg != "" || again.Output == nil || *again.Output != "hello team" {
		t.Errorf("get_run: %q %+v", msg, again)
	}
	var runs mcpListRunsOutput
	if msg := callTool(t, asMember, "list_runs", map[string]any{"job_id": j.ID}, &runs); msg != "" || len(runs.Runs) != 1 || runs.Runs[0].Output != nil {
		t.Errorf("list_runs: %q %+v, want the one run without output", msg, runs.Runs)
	}
	if msg := callTool(t, asMember, "run_job", map[string]any{"job_id": j.ID, "arguments": map[string]any{"NAMES": "team"}}, nil); !strings.Contains(msg, "no argument named NAMES") {
		t.Errorf("run with a misspelled argument: %q, want it refused", msg)
	}
	if msg := callTool(t, asMember, "cancel_run", map[string]any{"run_id": run.ID}, nil); !strings.Contains(msg, "not in progress") {
		t.Errorf("cancel a finished run: %q, want it refused", msg)
	}

	// Creating and deleting take the edit permission
	create := map[string]any{"project_id": projectID, "name": "made-by-agent", "script": "#!/bin/bash\necho made\n"}
	if msg := callTool(t, asMember, "create_job", create, nil); !strings.Contains(msg, "permission") {
		t.Errorf("create as a member without edit: %q, want a permission error", msg)
	}
	if msg := callTool(t, asMember, "update_job", map[string]any{"job_id": j.ID, "description": "changed"}, nil); !strings.Contains(msg, "permission") {
		t.Errorf("update as a member without edit: %q, want a permission error", msg)
	}
	if msg := callTool(t, asMember, "delete_job", map[string]any{"job_id": j.ID}, nil); !strings.Contains(msg, "permission") {
		t.Errorf("delete as a member without edit: %q, want a permission error", msg)
	}

	// Somebody outside the project learns nothing, not even that things exist
	asOutsider := env.mcpAs(outsider)
	var none mcpListProjectsOutput
	if msg := callTool(t, asOutsider, "list_projects", nil, &none); msg != "" || len(none.Projects) != 0 {
		t.Errorf("list_projects as an outsider: %q %+v, want nothing", msg, none.Projects)
	}
	for tool, args := range map[string]map[string]any{
		"list_jobs":  {"project_id": projectID},
		"get_job":    {"job_id": j.ID},
		"run_job":    {"job_id": j.ID},
		"list_runs":  {"job_id": j.ID},
		"get_run":    {"run_id": run.ID},
		"cancel_run": {"run_id": run.ID},
		"create_job": create,
		"update_job": {"job_id": j.ID, "description": "changed"},
		"delete_job": {"job_id": j.ID},
	} {
		if msg := callTool(t, asOutsider, tool, args, nil); !strings.Contains(msg, "not found") {
			t.Errorf("%s as an outsider: %q, want not found", tool, msg)
		}
	}
	if msg := callTool(t, asMember, "get_job", map[string]any{"job_id": hidden.ID}, nil); !strings.Contains(msg, "not found") {
		t.Errorf("get_job in a project the member is not in: %q, want not found", msg)
	}
	if n := len(runsOf(t, env.db, j)); n != 1 {
		t.Errorf("job has %d runs, want only the member's", n)
	}

	// An editor reads the script, creates a job and deletes it
	asEditor := env.mcpAs(editor)
	if msg := callTool(t, asEditor, "get_job", map[string]any{"job_id": j.ID}, &seen); msg != "" || seen.Script == nil || !strings.Contains(*seen.Script, "JANUS_ARG_NAME") {
		t.Errorf("get_job as an editor: %q, want the script", msg)
	}
	var created mcpJob
	create["description"] = "Made by an agent"
	create["arguments"] = []map[string]any{{"name": "TARGET", "allowed_values": []string{"staging", "production"}, "default_value": "staging"}, {"name": "COUNT", "type": "number"}}
	create["timeout_seconds"] = 120
	if msg := callTool(t, asEditor, "create_job", create, &created); msg != "" {
		t.Fatal(msg)
	}
	stored := env.db.Job.Query().Where(job.IDEQ(created.ID)).WithProject().WithVersions().OnlyX(ctx)
	if stored.Name != "made-by-agent" || stored.Edges.Project.ID != projectID || !stored.CreatedByAPI || stored.TimeoutSeconds != 120 || len(stored.Arguments) != 2 || stored.Arguments[1].Type != "number" || len(stored.Edges.Versions) != 1 {
		t.Errorf("stored job = %+v, want what was asked for, with a first version", stored)
	}
	if stored.Edges.Versions[0].ChangedByEmail != editor.Email {
		t.Errorf("first version is by %q, want the editor", stored.Edges.Versions[0].ChangedByEmail)
	}
	if msg := callTool(t, asEditor, "run_job", map[string]any{"job_id": created.ID, "arguments": map[string]any{"COUNT": "3"}}, &run); msg != "" || run.Status != "success" || *run.Output != "made" {
		t.Errorf("running the new job: %q %+v", msg, run)
	}
	jobsBeforeRefusals := env.db.Job.Query().CountX(ctx)
	for name, change := range map[string]func(map[string]any){
		"a name already taken": func(m map[string]any) {},
		"no shebang":           func(m map[string]any) { m["name"] = "other"; m["script"] = "echo hi" },
		"an argument type unknown": func(m map[string]any) {
			m["name"] = "other"
			m["arguments"] = []map[string]any{{"name": "A", "type": "boolean"}}
		},
		"an argument name with dash": func(m map[string]any) { m["name"] = "other"; m["arguments"] = []map[string]any{{"name": "my-arg"}} },
		"an argument listed twice": func(m map[string]any) {
			m["name"] = "other"
			m["arguments"] = []map[string]any{{"name": "A"}, {"name": "a"}}
		},
		"a default outside the list": func(m map[string]any) {
			m["name"] = "other"
			m["arguments"] = []map[string]any{{"name": "A", "allowed_values": []string{"x"}, "default_value": "y"}}
		},
		"a schedule without a cron": func(m map[string]any) { m["name"] = "other"; m["arguments"] = nil; m["schedule_enabled"] = true },
		"a bad cron": func(m map[string]any) {
			m["name"] = "other"
			m["arguments"] = nil
			m["schedule_enabled"] = true
			m["cron_schedule"] = "nonsense"
		},
		"a bad time zone": func(m map[string]any) { m["name"] = "other"; m["schedule_timezone"] = "Mars/Olympus" },
	} {
		attempt := map[string]any{}
		for k, v := range create {
			attempt[k] = v
		}
		change(attempt)
		if msg := callTool(t, asEditor, "create_job", attempt, nil); msg == "" {
			t.Errorf("create_job with %s was accepted", name)
		}
	}
	if n := env.db.Job.Query().CountX(ctx); n != jobsBeforeRefusals {
		t.Errorf("%d jobs exist, want %d: the refused ones must not have been created", n, jobsBeforeRefusals)
	}

	var deleted mcpDeleteJobOutput
	if msg := callTool(t, asEditor, "delete_job", map[string]any{"job_id": created.ID}, &deleted); msg != "" || !deleted.Deleted || deleted.Name != "made-by-agent" {
		t.Errorf("delete_job: %q %+v", msg, deleted)
	}
	if env.db.Job.Query().Where(job.IDEQ(created.ID)).ExistX(ctx) {
		t.Errorf("job still exists after delete_job")
	}
	if msg := callTool(t, asEditor, "delete_job", map[string]any{"job_id": created.ID}, nil); !strings.Contains(msg, "not found") {
		t.Errorf("deleting it again: %q, want not found", msg)
	}
	for action, want := range map[string]int{"job.create": 1, "job.delete": 1, "job.run": 2} {
		entries := env.db.Audit.Query().Where(audit.ActionEQ(action)).AllX(ctx)
		if len(entries) != want {
			t.Errorf("%d audit entries for %s, want %d", len(entries), action, want)
		}
		for _, e := range entries {
			if e.Source != "mcp" || e.ProjectID != projectID {
				t.Errorf("audit entry for %s has source %q project %d, want mcp and the project", action, e.Source, e.ProjectID)
			}
		}
	}
}

func TestMCPUpdateJobChangesOnlyWhatIsGiven(t *testing.T) {
	env := newMCPTestEnv(t, "mcpupdate")
	ctx := context.Background()
	j := createTestJob(t, env.db, "report")
	env.db.Job.UpdateOne(j).
		SetDescription("Original description").
		SetScript("#!/bin/bash\necho \"v1 $JANUS_ARG_TARGET\"\n").
		SetTimeoutSeconds(300).
		SetArguments([]schema.JobArgument{
			{Name: "TARGET", Type: "string", DefaultValue: "staging"},
			{Name: "TOKEN", Type: "string", DefaultValue: "hidden-default", Sensitive: true},
		}).
		SetNotifyOnFailureChannelIds([]int{7}).
		SetRequiresFileUpload(false).
		ExecX(ctx)
	other := env.db.Job.Create().SetName("taken").SetScript("#!/bin/bash\n").SetLastEditTime(time.Now()).SetLastRunTime(time.Now()).SetNextCronRunTime(time.Now()).SetProject(j.Edges.Project).SaveX(ctx)
	editor := createTestUser(t, env.db, "editor@example.com", j.Edges.Project, "Edit")
	session := env.mcpAs(editor)
	stored := func() *ent.Job {
		return env.db.Job.Query().Where(job.IDEQ(j.ID)).WithVersions().OnlyX(ctx)
	}

	// One field: the rest of the job is untouched, and the change is kept as a version
	var out mcpUpdateJobOutput
	if msg := callTool(t, session, "update_job", map[string]any{"job_id": j.ID, "script": "#!/bin/bash\necho \"v2 $JANUS_ARG_TARGET\"\n"}, &out); msg != "" {
		t.Fatal(msg)
	}
	now := stored()
	if !strings.Contains(now.Script, "v2") || now.Name != "report" || now.Description != "Original description" || now.TimeoutSeconds != 300 || len(now.Arguments) != 2 || now.Arguments[1].DefaultValue != "hidden-default" || len(now.NotifyOnFailureChannelIds) != 1 {
		t.Errorf("job after changing only the script = %+v, want everything else as it was", now)
	}
	if out.Changes != "Changed script" || out.Script == nil || !strings.Contains(*out.Script, "v2") {
		t.Errorf("update_job answered %+v, want the new script and what changed", out)
	}
	if len(now.Edges.Versions) != 1 || now.Edges.Versions[0].ChangedByEmail != editor.Email || !strings.Contains(now.Edges.Versions[0].Script, "v2") {
		t.Errorf("versions = %+v, want one by the editor with the new script", now.Edges.Versions)
	}
	entry := env.db.Audit.Query().Where(audit.ActionEQ("job.edit")).OnlyX(ctx)
	if entry.Source != "mcp" || entry.ActorEmail != editor.Email || entry.Details != "Changed script" {
		t.Errorf("audit entry = %+v, want the editor changing the script via mcp", entry)
	}
	var run mcpRun
	if msg := callTool(t, session, "run_job", map[string]any{"job_id": j.ID}, &run); msg != "" || *run.Output != "v2 staging" {
		t.Errorf("running the changed job: %q %+v, want the new script's output", msg, run.Output)
	}

	// Several fields, among them the arguments. A sensitive argument sent back the way
	// get_job shows it, without its default, keeps the default it had.
	update := map[string]any{
		"job_id":          j.ID,
		"name":            "weekly-report",
		"description":     "",
		"timeout_seconds": 90,
		"arguments": []map[string]any{
			{"name": "TARGET", "allowed_values": []string{"staging", "production"}, "default_value": "production"},
			{"name": "TOKEN", "sensitive": true},
		},
		"cron_schedule":     "0 6 * * 1",
		"schedule_enabled":  true,
		"schedule_timezone": "America/Chicago",
	}
	if msg := callTool(t, session, "update_job", update, &out); msg != "" {
		t.Fatal(msg)
	}
	now = stored()
	if now.Name != "weekly-report" || now.Description != "" || now.TimeoutSeconds != 90 || !now.ScheduleEnabled || now.CronSchedule != "0 6 * * 1" || now.ScheduleTimezone != "America/Chicago" {
		t.Errorf("job after the second change = %+v", now)
	}
	if len(now.Arguments) != 2 || now.Arguments[0].DefaultValue != "production" || len(now.Arguments[0].AllowedValues) != 2 || now.Arguments[1].DefaultValue != "hidden-default" || !now.Arguments[1].Sensitive {
		t.Errorf("arguments = %+v, want TARGET changed and TOKEN with its hidden default kept", now.Arguments)
	}
	if out.Changes != "Changed name, description, arguments, schedule, timeout" {
		t.Errorf("changes = %q, want everything that was sent and not the script", out.Changes)
	}
	cronJobMapLock.Lock()
	_, scheduled := cronJobs[j.ID]
	cronJobMapLock.Unlock()
	if !scheduled || !now.NextCronRunTime.After(time.Now()) {
		t.Errorf("the job was not put on its schedule")
	}
	if msg := callTool(t, session, "update_job", map[string]any{"job_id": j.ID, "schedule_enabled": false}, nil); msg != "" {
		t.Fatal(msg)
	}
	cronJobMapLock.Lock()
	_, scheduled = cronJobs[j.ID]
	cronJobMapLock.Unlock()
	if scheduled || stored().CronSchedule != "0 6 * * 1" {
		t.Errorf("turning the schedule off should stop it and keep the cron expression")
	}
	if msg := callTool(t, session, "update_job", map[string]any{"job_id": j.ID, "arguments": []map[string]any{}}, nil); msg != "" || len(stored().Arguments) != 0 {
		t.Errorf("an empty argument list should remove every argument: %q %+v", msg, stored().Arguments)
	}

	// Changes that are refused leave the job as it was
	before := stored()
	for name, change := range map[string]map[string]any{
		"nothing to change":        {},
		"a name already taken":     {"name": other.Name},
		"an empty name":            {"name": "  "},
		"a script with no shebang": {"script": "echo hi"},
		"a timeout of zero":        {"timeout_seconds": 0},
		"a bad cron":               {"schedule_enabled": true, "cron_schedule": "nonsense"},
		"a bad time zone":          {"schedule_timezone": "Mars/Olympus"},
		"an unknown argument type": {"arguments": []map[string]any{{"name": "A", "type": "boolean"}}},
		"a schedule with an argument that has no default": {"schedule_enabled": true, "arguments": []map[string]any{{"name": "A"}}},
	} {
		change["job_id"] = j.ID
		if msg := callTool(t, session, "update_job", change, nil); msg == "" {
			t.Errorf("update_job with %s was accepted", name)
		}
	}
	after := stored()
	if after.Name != before.Name || after.Script != before.Script || after.ScheduleEnabled != before.ScheduleEnabled || after.TimeoutSeconds != before.TimeoutSeconds || len(after.Edges.Versions) != len(before.Edges.Versions) {
		t.Errorf("a refused change altered the job or added a version")
	}
	removeCronJob(j)
}

func TestMCPRunJobWaitsOnlyAsLongAsAsked(t *testing.T) {
	env := newMCPTestEnv(t, "mcpwait")
	j := slowJob(t, env.db, "long")
	member := createTestUser(t, env.db, "member@example.com", j.Edges.Project, "View")
	needsFile := createTestJob(t, env.db, "upload")
	env.db.Job.UpdateOne(needsFile).SetRequiresFileUpload(true).ExecX(context.Background())
	env.db.ProjectUser.Create().SetProject(needsFile.Edges.Project).SetUser(member).SaveX(context.Background())
	session := env.mcpAs(member)

	var run mcpRun
	started := time.Now()
	if msg := callTool(t, session, "run_job", map[string]any{"job_id": j.ID, "wait_seconds": 1}, &run); msg != "" {
		t.Fatal(msg)
	}
	if run.Status != "running" || time.Since(started) > 10*time.Second {
		t.Fatalf("run_job returned status %q after %v, want it back while still running", run.Status, time.Since(started))
	}
	var stopped mcpRun
	if msg := callTool(t, session, "cancel_run", map[string]any{"run_id": run.ID}, &stopped); msg != "" || stopped.Status != "cancelled" {
		t.Errorf("cancel_run: %q status %q, want cancelled", msg, stopped.Status)
	}
	waitForRun(t, env.db, run.ID)

	if msg := callTool(t, session, "run_job", map[string]any{"job_id": j.ID, "wait_seconds": 600}, nil); !strings.Contains(msg, "wait_seconds") {
		t.Errorf("wait_seconds of 600: %q, want it refused", msg)
	}
	if msg := callTool(t, session, "run_job", map[string]any{"job_id": needsFile.ID}, nil); !strings.Contains(msg, "needs a file") {
		t.Errorf("running a job that needs a file: %q, want it refused", msg)
	}
}

func TestMCPJobsThatNeedAFile(t *testing.T) {
	env := newMCPTestEnv(t, "mcpfile")
	ctx := context.Background()
	plain := createTestJob(t, env.db, "plain")
	editor := createTestUser(t, env.db, "editor@example.com", plain.Edges.Project, "Edit")
	session := env.mcpAs(editor)

	// An agent creates a job that needs a file
	var created mcpJob
	create := map[string]any{
		"project_id":           plain.Edges.Project.ID,
		"name":                 "checksum",
		"script":               "#!/bin/bash\nwc -c < file | tr -d ' '\nsha256sum file | cut -d' ' -f1\n",
		"requires_file_upload": true,
	}
	if msg := callTool(t, session, "create_job", create, &created); msg != "" {
		t.Fatal(msg)
	}
	if !created.RequiresFileUpload || !env.db.Job.GetX(ctx, created.ID).RequiresFileUpload {
		t.Fatalf("the job was created without its file requirement: %+v", created)
	}
	runWith := func(file any) (mcpRun, string) {
		args := map[string]any{"job_id": created.ID, "wait_seconds": 30}
		if file != nil {
			args["file_base64"] = file
		}
		var run mcpRun
		msg := callTool(t, session, "run_job", args, &run)
		return run, msg
	}
	wantOutput := func(file []byte) string {
		sum := sha256.Sum256(file)
		return strconv.Itoa(len(file)) + "\n" + hex.EncodeToString(sum[:])
	}

	// Every byte value arrives as it was sent
	small := make([]byte, 0, 512)
	for i := 0; i < 512; i++ {
		small = append(small, byte(i))
	}
	run, msg := runWith(base64.StdEncoding.EncodeToString(small))
	if msg != "" || run.Status != "success" || *run.Output != wantOutput(small) {
		t.Fatalf("run with a small file: %q %+v, want output %q", msg, run, wantOutput(small))
	}
	entry := env.db.Audit.Query().Where(audit.ActionEQ("job.run")).OnlyX(ctx)
	if !strings.Contains(entry.Details, "with a file of 512 bytes") {
		t.Errorf("audit details = %q, want the size of the file", entry.Details)
	}
	// Encoders differ: the URL-safe alphabet, no padding and line breaks are all read
	odd := strings.TrimRight(base64.URLEncoding.EncodeToString(small[:254]), "=")
	run, msg = runWith(odd[:40] + "\n" + odd[40:])
	if msg != "" || *run.Output != wantOutput(small[:254]) {
		t.Errorf("run with URL-safe base64 broken over lines: %q %+v", msg, run.Output)
	}
	// A request well past the SDK's own 4 MiB limit
	large := make([]byte, 6<<20)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	run, msg = runWith(base64.StdEncoding.EncodeToString(large))
	if msg != "" || run.Status != "success" || *run.Output != wantOutput(large) {
		t.Fatalf("run with a 6 MB file: %q status %q output %v", msg, run.Status, run.Output)
	}
	// An empty file is still a file
	if run, msg = runWith(""); msg != "" || *run.Output != wantOutput(nil) {
		t.Errorf("run with an empty file: %q %+v", msg, run.Output)
	}

	runs := env.db.JobHistory.Query().CountX(ctx)
	if _, msg = runWith(nil); !strings.Contains(msg, "file_base64") {
		t.Errorf("run without the file: %q, want to be told to send file_base64", msg)
	}
	if _, msg = runWith("not base64 at all!"); !strings.Contains(msg, "not valid base64") {
		t.Errorf("run with a bad file: %q, want it refused", msg)
	}
	if msg = callTool(t, session, "run_job", map[string]any{"job_id": plain.ID, "file_base64": "aGk="}, nil); !strings.Contains(msg, "does not take a file") {
		t.Errorf("a file for a job that takes none: %q, want it refused", msg)
	}
	if now := env.db.JobHistory.Query().CountX(ctx); now != runs {
		t.Errorf("%d runs were started by refused calls", now-runs)
	}
	if msg = callTool(t, session, "run_job", map[string]any{"job_id": plain.ID, "file_base64": ""}, nil); msg != "" {
		t.Errorf("an empty file_base64 for a job that takes no file should be ignored: %q", msg)
	}

	// An agent can change the script of such a job without losing the requirement, and
	// can take the requirement away
	var updated mcpUpdateJobOutput
	if msg = callTool(t, session, "update_job", map[string]any{"job_id": created.ID, "script": "#!/bin/bash\ncat file\n"}, &updated); msg != "" || !updated.RequiresFileUpload {
		t.Fatalf("changing the script: %q requires_file_upload = %v, want it kept", msg, updated.RequiresFileUpload)
	}
	if run, msg = runWith(base64.StdEncoding.EncodeToString([]byte("hello from a file"))); msg != "" || *run.Output != "hello from a file" {
		t.Errorf("run after the change: %q %+v", msg, run.Output)
	}
	if msg = callTool(t, session, "update_job", map[string]any{"job_id": created.ID, "requires_file_upload": false, "script": "#!/bin/bash\necho no file\n"}, &updated); msg != "" || updated.RequiresFileUpload || updated.Changes != "Changed script, run settings" {
		t.Fatalf("removing the requirement: %q %+v", msg, updated)
	}
	if run, msg = runWith(nil); msg != "" || *run.Output != "no file" {
		t.Errorf("run without a file once none is needed: %q %+v", msg, run.Output)
	}
	if msg = callTool(t, session, "update_job", map[string]any{"job_id": plain.ID, "requires_file_upload": true}, &updated); msg != "" || !env.db.Job.GetX(ctx, plain.ID).RequiresFileUpload {
		t.Errorf("adding the requirement to a job: %q", msg)
	}
}

func TestMCPRequestSizeLimit(t *testing.T) {
	if got := mcpMaxRequestBytes(Config{}); got != 64<<20 {
		t.Errorf("limit with nothing configured = %d, want 64 MiB", got)
	}
	if got := mcpMaxRequestBytes(Config{MCPMaxRequestMB: 200}); got != 200<<20 {
		t.Errorf("limit configured as 200 = %d", got)
	}
	if got := mcpMaxFileBytes(Config{}); got < 45<<20 || base64.StdEncoding.EncodedLen(int(got)) >= 64<<20 {
		t.Errorf("largest file = %d, want at least 45 MB and to fit in the request once encoded", got)
	}

	// A server with a 1 MB limit
	env := newMCPTestEnv(t, "mcplimit")
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "member@example.com", j.Edges.Project, "View")
	if err := reloadAPIKeys(env.db); err != nil {
		t.Fatal(err)
	}
	config := Config{ServerURL: env.config.ServerURL, MCPMaxRequestMB: 1}
	e := echo.New()
	e.Any("/mcp", mcpHandler(env.db, config), middlewareMCPAuth(env.db, config))
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	post := func(body []byte, key string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	call := func(padding int) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_projects","arguments":{},"_meta":{"pad":"` + strings.Repeat("a", padding) + `"}}}`)
	}
	if status := post(call(512<<10), u.APIKey); status != http.StatusOK {
		t.Errorf("a request under the limit: status = %d, want 200", status)
	}
	if status := post(call(2<<20), u.APIKey); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a request over the limit: status = %d, want 413", status)
	}
	// Whoever has no key or token is turned away before any of the body is looked at
	if status := post(call(2<<20), ""); status != http.StatusUnauthorized {
		t.Errorf("a large request without credentials: status = %d, want 401", status)
	}
}

func TestMCPAcceptsAnAPIKeyOnlyWhileItsUserExists(t *testing.T) {
	env := newMCPTestEnv(t, "mcpapikey")
	j := createTestJob(t, env.db, "any")
	u := createTestUser(t, env.db, "member@example.com", j.Edges.Project, "View")
	if err := reloadAPIKeys(env.db); err != nil {
		t.Fatal(err)
	}
	// As the bearer token too, for clients that can only send that header
	if _, err := env.mcpSession(http.Header{"Authorization": {"Bearer " + u.APIKey}}); err != nil {
		t.Errorf("api key as a bearer token: %v", err)
	}
	if resp, _ := env.request(http.MethodPost, "/mcp", nil, http.Header{"X-Api-Key": {"not-a-key"}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("made up api key: status = %d, want 401", resp.StatusCode)
	}
	// The key cache is not told about the deletion, the endpoint must not rely on it
	env.db.User.DeleteOne(u).ExecX(context.Background())
	if resp, _ := env.request(http.MethodPost, "/mcp", nil, http.Header{"X-Api-Key": {u.APIKey}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("api key of a deleted user: status = %d, want 401", resp.StatusCode)
	}
}

func TestTailOutputKeepsTheEnd(t *testing.T) {
	if out, cut := tailOutput("short", 100); out != "short" || cut {
		t.Errorf("short output was changed")
	}
	long := strings.Repeat("line one\n", 50) + "the last line"
	out, cut := tailOutput(long, 40)
	if !cut || len(out) > 40 || !strings.HasSuffix(out, "the last line") || !strings.HasPrefix(out, "line one\n") {
		t.Errorf("tail = %q cut = %v, want whole lines from the end", out, cut)
	}
}
