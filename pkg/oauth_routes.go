package pkg

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/user"
	"golang.org/x/time/rate"
)

// The HTTP side of the authorization server described in oauth.go, and where the MCP
// endpoint and everything it needs is put on the router.

const (
	oauthAuthorizePath = "/oauth/authorize"
	// loginReturnCookie remembers the authorization request a person was in the middle of
	// while they sign in, including a trip to a single sign-on provider and back
	loginReturnCookie       = "janus_login_return"
	loginReturnCookieMaxAge = 10 * time.Minute
	// sameSiteRetryParam marks an authorization request that has already been reloaded from
	// one of Janus's own pages, see oauthAuthorizePage
	sameSiteRetryParam = "_s"
)

// registerMCPRoutes adds the MCP endpoint, the OAuth endpoints MCP clients sign in through
// and the page where people manage the apps they connected
func registerMCPRoutes(e *echo.Echo, db *ent.Client, config *Config) {
	// Discovery, open to any origin: this is public information clients read first
	public := func(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) {
		e.GET(path, h, append([]echo.MiddlewareFunc{oauthCORS}, m...)...)
		e.OPTIONS(path, h, oauthCORS)
	}
	public("/.well-known/oauth-protected-resource", oauthProtectedResourceMetadata(*config))
	public("/.well-known/oauth-protected-resource/mcp", oauthProtectedResourceMetadata(*config))
	public("/.well-known/oauth-authorization-server", oauthServerMetadata(*config))

	// Anyone can register a client, so registrations from one address are limited
	registerLimit := middleware.RateLimiter(middleware.NewRateLimiterMemoryStoreWithConfig(middleware.RateLimiterMemoryStoreConfig{
		Rate:      rate.Every(10 * time.Second),
		Burst:     10,
		ExpiresIn: 10 * time.Minute,
	}))
	e.POST("/oauth/register", oauthRegisterClient(db), oauthCORS, registerLimit)
	e.OPTIONS("/oauth/register", oauthRegisterClient(db), oauthCORS)
	e.POST("/oauth/token", oauthToken(db), oauthCORS)
	e.OPTIONS("/oauth/token", oauthToken(db), oauthCORS)

	e.GET(oauthAuthorizePath, oauthAuthorizePage(db, *config))
	e.POST(oauthAuthorizePath, oauthAuthorizeDecision(db, *config))

	e.Any("/mcp", mcpHandler(db, *config), oauthCORS, middlewareMCPAuth(db, *config))

	e.GET("/profile/connected-apps", renderConnectedAppsPage(db, *config), middlewareMustBeLoggedIn(db))
	e.POST("/profile/connected-apps/:id/disconnect", formDisconnectApp(db, *config), middlewareMustBeLoggedIn(db))
}

// oauthCORS lets browser based MCP clients call the endpoints it wraps from any origin.
// None of them act on a cookie: the caller has to present a code, a token or an API key
// itself, so there is nothing here another site could borrow from a signed in browser.
func oauthCORS(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		h := c.Response().Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, X-API-Key, Mcp-Protocol-Version, Mcp-Session-Id, Last-Event-ID")
		h.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
		h.Set("Access-Control-Max-Age", "600")
		if c.Request().Method == http.MethodOptions {
			return c.NoContent(http.StatusNoContent)
		}
		return next(c)
	}
}

// oauthProtectedResourceMetadata tells a client which authorization server issues tokens
// for the MCP endpoint (RFC 9728)
func oauthProtectedResourceMetadata(config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]any{
			"resource":                 mcpResourceURL(config),
			"authorization_servers":    []string{oauthIssuer(config)},
			"scopes_supported":         []string{oauthScope},
			"bearer_methods_supported": []string{"header"},
			"resource_name":            config.BrandName,
		})
	}
}

// oauthServerMetadata tells a client where the authorization server's endpoints are and
// what it supports (RFC 8414)
func oauthServerMetadata(config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		issuer := oauthIssuer(config)
		return c.JSON(http.StatusOK, map[string]any{
			"issuer":                                         issuer,
			"authorization_endpoint":                         issuer + oauthAuthorizePath,
			"token_endpoint":                                 issuer + "/oauth/token",
			"registration_endpoint":                          issuer + "/oauth/register",
			"response_types_supported":                       []string{"code"},
			"response_modes_supported":                       []string{"query"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"none"},
			"scopes_supported":                               []string{oauthScope},
			"client_id_metadata_document_supported":          true,
			"authorization_response_iss_parameter_supported": true,
		})
	}
}

// writeOAuthError answers an OAuth client with an error in the protocol's JSON form
func writeOAuthError(c echo.Context, err error) error {
	var oe *oauthError
	if errors.As(err, &oe) {
		return c.JSON(oe.Status, map[string]string{"error": oe.Code, "error_description": oe.Description})
	}
	slog.Error("oauth request failed", "path", c.Request().URL.Path, "error", err)
	return c.JSON(http.StatusInternalServerError, map[string]string{"error": "server_error", "error_description": "internal error"})
}

// oauthRegisterClient is dynamic client registration (RFC 7591). Every client is registered
// as a public client whatever it asks for, the answer says so.
func oauthRegisterClient(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		var body struct {
			ClientName   string   `json:"client_name"`
			RedirectURIs []string `json:"redirect_uris"`
		}
		raw, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, 64*1024))
		if err != nil || json.Unmarshal(raw, &body) != nil {
			return writeOAuthError(c, &oauthError{Code: "invalid_client_metadata", Description: "expected a JSON object of client metadata", Status: http.StatusBadRequest})
		}
		client, err := registerOAuthClient(c.Request().Context(), db, body.ClientName, body.RedirectURIs)
		if err != nil {
			return writeOAuthError(c, err)
		}
		slog.Info("oauth client registered", "client_id", client.ClientID, "name", client.Name, "ip", c.RealIP())
		c.Response().Header().Set("Cache-Control", "no-store")
		return c.JSON(http.StatusCreated, map[string]any{
			"client_id":                  client.ClientID,
			"client_id_issued_at":        client.CreatedAt.Unix(),
			"client_name":                client.Name,
			"redirect_uris":              client.RedirectUris,
			"grant_types":                []string{"authorization_code", "refresh_token"},
			"response_types":             []string{"code"},
			"token_endpoint_auth_method": "none",
		})
	}
}

// oauthToken is the token endpoint: it exchanges an authorization code, or a refresh
// token, for a new pair of tokens
func oauthToken(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		ctx := c.Request().Context()
		var tokens *oauthTokens
		var err error
		switch c.FormValue("grant_type") {
		case "authorization_code":
			tokens, err = exchangeAuthorizationCode(ctx, db, c.FormValue("client_id"), c.FormValue("code"), c.FormValue("code_verifier"), c.FormValue("redirect_uri"), c.FormValue("resource"))
		case "refresh_token":
			tokens, err = refreshOAuthTokens(ctx, db, c.FormValue("client_id"), c.FormValue("refresh_token"), c.FormValue("resource"))
		default:
			err = &oauthError{Code: "unsupported_grant_type", Description: "grant_type must be authorization_code or refresh_token", Status: http.StatusBadRequest}
		}
		if err != nil {
			return writeOAuthError(c, err)
		}
		return c.JSON(http.StatusOK, tokens)
	}
}

// sessionUser returns the signed in user of a browser request, or nil. Unlike
// middlewareMustBeLoggedIn it leaves what to do about nobody being signed in to the caller.
func sessionUser(c echo.Context, db *ent.Client) *ent.User {
	s, err := getSession(c)
	if err != nil {
		return nil
	}
	userID, ok := s.Values["userID"].(int)
	if !ok {
		return nil
	}
	u, err := db.User.Query().WithProjectUsers().Where(user.IDEQ(userID)).Only(c.Request().Context())
	if err != nil {
		if !ent.IsNotFound(err) {
			slog.Error("error loading session user", "error", err)
		}
		return nil
	}
	globalRole := "user"
	if u.Admin {
		globalRole = "admin"
	}
	c.Set(contextKeyCurrentUser, u)
	c.Set("userID", u.ID)
	c.Set("email", u.Email)
	c.Set("globalRole", globalRole)
	return u
}

// setLoginReturn remembers the authorization request to come back to after signing in.
// It reports false when the request is too long to remember.
func setLoginReturn(c echo.Context, pathAndQuery string) bool {
	value := base64.RawURLEncoding.EncodeToString([]byte(pathAndQuery))
	if len(value) > 3800 {
		return false
	}
	c.SetCookie(&http.Cookie{
		Name:     loginReturnCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   int(loginReturnCookieMaxAge.Seconds()),
		HttpOnly: true,
		Secure:   true,
		// Lax, not Strict: it has to survive the redirect back from a single sign-on provider
		SameSite: http.SameSiteLaxMode,
	})
	return true
}

// takeLoginReturn says where to send somebody who has just signed in: back to the
// authorization request they were in the middle of, otherwise the dashboard. The only place
// it will ever send anyone is the authorization page, so it cannot be used to redirect
// people elsewhere.
func takeLoginReturn(c echo.Context) string {
	cookie, err := c.Cookie(loginReturnCookie)
	if err != nil || cookie.Value == "" {
		return "/"
	}
	c.SetCookie(&http.Cookie{Name: loginReturnCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || !strings.HasPrefix(string(raw), oauthAuthorizePath+"?") {
		return "/"
	}
	return string(raw)
}

// parseAuthorizeRequest validates an authorization request. It fails in one of two ways.
// While the client and where to send it back are not established, the problem can only be
// shown to the person (pageError): sending an error to an address nobody vouched for would
// make Janus an open redirect. After that the error goes back to the client (clientError).
func parseAuthorizeRequest(c echo.Context, db *ent.Client, config Config, param func(string) string) (req authorizeRequest, pageError string, clientError *oauthError) {
	client, err := resolveOAuthClient(c.Request().Context(), db, param("client_id"))
	if err != nil {
		if errors.Is(err, errUnknownOAuthClient) {
			return req, "This app is not registered with " + config.BrandName + ". Remove the connection in the app and add it again.", nil
		}
		return req, "The app that sent you here could not be verified: " + err.Error(), nil
	}
	req.Client = client
	req.RedirectURI = param("redirect_uri")
	if !redirectURIAllowed(client.RedirectURIs, req.RedirectURI) {
		return req, "The app that sent you here asked to be sent back to an address it has not registered.", nil
	}
	req.State = param("state")
	invalid := func(code string, description string) (authorizeRequest, string, *oauthError) {
		return req, "", &oauthError{Code: code, Description: description, Status: http.StatusBadRequest}
	}
	if param("response_type") != "code" {
		return invalid("unsupported_response_type", "response_type must be code")
	}
	req.CodeChallenge = param("code_challenge")
	if req.CodeChallenge == "" {
		return invalid("invalid_request", "code_challenge is required")
	}
	if param("code_challenge_method") != "S256" {
		return invalid("invalid_request", "code_challenge_method must be S256")
	}
	if len(req.CodeChallenge) < 43 || len(req.CodeChallenge) > 128 {
		return invalid("invalid_request", "code_challenge is not a valid S256 challenge")
	}
	if len(req.State) > 2000 {
		return invalid("invalid_request", "state is too long")
	}
	req.Resource = mcpResourceURL(config)
	if resource := param("resource"); resource != "" && !sameResource(resource, req.Resource) {
		return invalid("invalid_target", "resource must be "+req.Resource)
	}
	// Scopes are not checked: there is one, and every token gets it
	return req, "", nil
}

// redirectToClient sends the browser back to the client with the answer to its request
func redirectToClient(c echo.Context, config Config, req authorizeRequest, params map[string]string) error {
	u, err := url.Parse(req.RedirectURI)
	if err != nil {
		return renderErrorPage(c, "The app's return address is not valid", http.StatusBadRequest)
	}
	q := u.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	if req.State != "" {
		q.Set("state", req.State)
	}
	// Lets the client check the answer came from the server it asked (RFC 9207)
	q.Set("iss", oauthIssuer(config))
	u.RawQuery = q.Encode()
	return c.Redirect(http.StatusFound, u.String())
}

func redirectErrorToClient(c echo.Context, config Config, req authorizeRequest, e *oauthError) error {
	return redirectToClient(c, config, req, map[string]string{"error": e.Code, "error_description": e.Description})
}

// oauthAuthorizePage is where an MCP client sends a person to approve it. Somebody who is
// not signed in is sent to sign in first and comes back here afterwards.
func oauthAuthorizePage(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		setConsentPageHeaders(c)
		query := c.QueryParams()
		self := sessionUser(c, db)
		if self == nil {
			// The session cookie is SameSite=Strict, so a browser leaves it out when it arrives
			// here from another site, which is how every authorization request arrives. Reload
			// the request once from a page of our own, then the cookie comes along if there is one.
			if query.Get(sameSiteRetryParam) == "" {
				query.Set(sameSiteRetryParam, "1")
				return c.Render(http.StatusOK, "oauth-continue", map[string]any{"URL": oauthAuthorizePath + "?" + query.Encode()})
			}
			query.Del(sameSiteRetryParam)
			if !setLoginReturn(c, oauthAuthorizePath+"?"+query.Encode()) {
				return renderErrorPage(c, "The app's authorization request is too long", http.StatusBadRequest)
			}
			return c.Redirect(http.StatusFound, "/login")
		}
		req, pageError, clientError := parseAuthorizeRequest(c, db, config, query.Get)
		if pageError != "" {
			return renderErrorPage(c, pageError, http.StatusBadRequest)
		}
		if clientError != nil {
			return redirectErrorToClient(c, config, req, clientError)
		}
		return c.Render(http.StatusOK, "oauth-consent", consentPageData(req, self, query.Get("resource")))
	}
}

// consentPageData is what the consent page shows and what its form posts back
func consentPageData(req authorizeRequest, self *ent.User, resourceParam string) map[string]any {
	redirectHost := ""
	redirectLocal := false
	if u, err := url.Parse(req.RedirectURI); err == nil {
		redirectHost = u.Host
		redirectLocal = isLoopbackHost(u.Hostname())
	}
	// A metadata document proves the client controls the web address it is published at.
	// A client that registered itself has proved nothing, its name is whatever it chose.
	verifiedHost := ""
	if req.Client.MetadataDocument {
		if u, err := url.Parse(req.Client.ID); err == nil {
			verifiedHost = u.Host
		}
	}
	return map[string]any{
		"ClientName":    req.Client.Name,
		"VerifiedHost":  verifiedHost,
		"RedirectHost":  redirectHost,
		"RedirectLocal": redirectLocal,
		"UserEmail":     self.Email,
		"IsAdminUser":   self.Admin,
		"ClientID":      req.Client.ID,
		"RedirectURI":   req.RedirectURI,
		"State":         req.State,
		"CodeChallenge": req.CodeChallenge,
		"Resource":      resourceParam,
	}
}

// setConsentPageHeaders keeps the consent page out of frames, so another site cannot lay
// its own page over the Allow button, and out of caches
func setConsentPageHeaders(c echo.Context) {
	h := c.Response().Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
}

// oauthAuthorizeDecision takes the answer from the consent page. The form carries the
// whole authorization request again and it is validated again, nothing is trusted from
// the earlier page view.
func oauthAuthorizeDecision(db *ent.Client, config Config) echo.HandlerFunc {
	crossOrigin := http.NewCrossOriginProtection()
	return func(c echo.Context) error {
		setConsentPageHeaders(c)
		// Approving has to come from the consent page itself, never from another site's form
		if err := crossOrigin.Check(c.Request()); err != nil {
			return renderErrorPage(c, "This request did not come from the approval page", http.StatusForbidden)
		}
		self := sessionUser(c, db)
		if self == nil {
			return renderErrorPage(c, "You are no longer signed in. Go back to the app and connect again.", http.StatusUnauthorized)
		}
		req, pageError, clientError := parseAuthorizeRequest(c, db, config, c.FormValue)
		if pageError != "" {
			return renderErrorPage(c, pageError, http.StatusBadRequest)
		}
		if clientError != nil {
			return redirectErrorToClient(c, config, req, clientError)
		}
		if c.FormValue("decision") != "allow" {
			return redirectErrorToClient(c, config, req, &oauthError{Code: "access_denied", Description: "the user did not approve the request"})
		}
		code, err := createAuthorizationCode(c.Request().Context(), db, self, req)
		if err != nil {
			slog.Error("failed to create authorization code", "error", err)
			return redirectErrorToClient(c, config, req, &oauthError{Code: "server_error", Description: "internal error"})
		}
		recordAudit(c, db, auditEntry{Action: "oauth.connect", TargetType: "app", TargetName: req.Client.Name, Details: "Approved access for " + describeOAuthClient(req.Client)})
		return redirectToClient(c, config, req, map[string]string{"code": code})
	}
}

// describeOAuthClient names a client for the audit log, with where it comes from when
// that is known
func describeOAuthClient(client *oauthClient) string {
	if client.MetadataDocument {
		return client.Name + " (" + client.ID + ")"
	}
	return client.Name + " (registered itself)"
}
