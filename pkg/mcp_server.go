package pkg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The MCP endpoint lets an AI agent work with Janus as one of its users: find jobs, run
// them, read what they printed, and create, change or delete jobs where that user may. It is served
// at /mcp over streamable HTTP. A request acts as the user whose OAuth access token or API
// key it carries, and every tool applies the same project permissions as the web UI.
// The tools themselves are in mcp_tools.go.

// mcpCaller is who an MCP request acts as
type mcpCaller struct {
	UserID int
	Email  string
	// App names the client the request came through when it signed in with OAuth, it is
	// empty for a request made with an API key
	App string
	IP  string
}

type mcpCallerKey struct{}

// bearerToken returns the token of an "Authorization: Bearer" header, or ""
func bearerToken(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// middlewareMCPAuth works out who an MCP request acts as. It accepts an OAuth access
// token, or the user's API key sent either as X-API-Key or as the bearer token. A request
// with neither is told where to find the authorization server, which is how MCP clients
// discover that they need to send their user through the OAuth flow.
func middlewareMCPAuth(db *ent.Client, config Config) echo.MiddlewareFunc {
	challenge := fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="%s"`, oauthIssuer(config), oauthScope)
	unauthorized := func(c echo.Context, presentedCredentials bool) error {
		header := challenge
		message := "sign in with OAuth, or send an API key in the X-API-Key header"
		if presentedCredentials {
			header += `, error="invalid_token"`
			message = "the access token or API key is not valid, or has expired"
		}
		c.Response().Header().Set("WWW-Authenticate", header)
		return c.JSON(http.StatusUnauthorized, APIError{ErrorMessage: message})
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := c.Request().Context()
			token := bearerToken(c.Request())
			apiKey := c.Request().Header.Get("X-API-Key")
			var u *ent.User
			app := ""
			if strings.HasPrefix(token, oauthAccessTokenPrefix) {
				tokenUser, grant, err := userForAccessToken(ctx, db, token)
				if err != nil {
					if errors.Is(err, errInvalidAccessToken) {
						return unauthorized(c, true)
					}
					slog.Error("failed to check access token", "error", err)
					return c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "internal error"})
				}
				u, app = tokenUser, grant.ClientName
			} else {
				if apiKey == "" {
					apiKey = token
				}
				if apiKey == "" {
					return unauthorized(c, false)
				}
				apiKeysLock.RLock()
				cached, ok := apiKeys[apiKey]
				apiKeysLock.RUnlock()
				if !ok {
					return unauthorized(c, true)
				}
				// The cache says whose key it is, the user is read fresh so a deleted one is refused
				fresh, err := db.User.Get(ctx, cached.ID)
				if err != nil {
					if ent.IsNotFound(err) {
						return unauthorized(c, true)
					}
					slog.Error("failed to load api key user", "error", err)
					return c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "internal error"})
				}
				u = fresh
			}
			globalRole := "user"
			if u.Admin {
				globalRole = "admin"
			}
			c.Set("userID", u.ID)
			c.Set("email", u.Email)
			c.Set("globalRole", globalRole)
			caller := mcpCaller{UserID: u.ID, Email: u.Email, App: app, IP: c.RealIP()}
			c.SetRequest(c.Request().WithContext(context.WithValue(ctx, mcpCallerKey{}, caller)))
			return next(c)
		}
	}
}

// mcpHandler serves the MCP endpoint. It keeps no sessions: every request stands on its
// own and is answered by a server built for the caller the request authenticated as, so
// one caller's tools can never be reached with another's credentials.
// defaultMCPMaxRequestMB is used when the configuration does not say
const defaultMCPMaxRequestMB = 64

// mcpMaxRequestBytes is the largest request body /mcp reads. The SDK's own default is 4 MiB,
// too little for a run_job call that carries a file. Only authenticated callers get this
// far, the token or key is checked before any of the body is read.
func mcpMaxRequestBytes(config Config) int64 {
	mb := config.MCPMaxRequestMB
	if mb <= 0 {
		mb = defaultMCPMaxRequestMB
	}
	return int64(mb) << 20
}

// mcpMaxFileBytes is about the largest file that fits in a request once it is base64 and
// wrapped in the tool call, for telling an agent what it can send
func mcpMaxFileBytes(config Config) int64 {
	return mcpMaxRequestBytes(config)/4*3 - 64*1024
}

func mcpHandler(db *ent.Client, config Config) echo.HandlerFunc {
	schemas := mcp.NewSchemaCache()
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		caller, ok := r.Context().Value(mcpCallerKey{}).(mcpCaller)
		if !ok {
			return nil
		}
		return newMCPServer(db, config, caller, schemas)
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// The SDK refuses requests that reach a loopback address under another host name, to
		// protect servers that trust whoever can reach them from a web page that rebinds DNS.
		// That is exactly what a reverse proxy on the same machine looks like, and nothing here
		// trusts the network: every request has to carry a token or key of its own.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        mcpMaxRequestBytes(config),
	})
	return echo.WrapHandler(handler)
}

const mcpInstructions = `Janus runs jobs: scripts that people have written, grouped into projects. ` +
	`Use list_projects and list_jobs to find a job, and get_job to see the arguments it takes before running it. ` +
	`run_job starts a run and waits a short while for it to finish. If the run is still going, call get_run with its id to follow it. ` +
	`A job whose requires_file_upload is true takes a file with every run: send its bytes base64 encoded in run_job's file_base64, and the script reads it as ./file. ` +
	`A run's output is whatever the script printed. ` +
	`You act as the signed in user and can only see the projects they are a member of. ` +
	`Creating, changing and deleting jobs needs the edit permission on the project, which list_projects reports as can_edit. ` +
	`update_job changes only the fields you give it, and every change is kept as a version. ` +
	`Deleting a job also deletes its run history and cannot be undone, so confirm with the user first.`

func newMCPServer(db *ent.Client, config Config, caller mcpCaller, schemas *mcp.SchemaCache) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "janus",
		Title:   config.BrandName,
		Version: "1.0.0",
	}, &mcp.ServerOptions{
		Instructions: mcpInstructions,
		SchemaCache:  schemas,
		// Nothing but tools: no logging, prompts or resources
		Capabilities: &mcp.ServerCapabilities{},
	})
	addMCPTools(server, &mcpTools{db: db, config: config, caller: caller})
	return server
}
