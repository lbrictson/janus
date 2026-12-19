package pkg

import (
	"context"
	"errors"
	"github.com/gorilla/sessions"
	"github.com/labstack/echo-contrib/session"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/user"
	"github.com/markbates/goth"
	"github.com/markbates/goth/gothic"
	"github.com/markbates/goth/providers/azureadv2"
	"github.com/markbates/goth/providers/google"
	"github.com/markbates/goth/providers/openidConnect"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

func loginPage(db *ent.Client, config *Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		authConfig, err := getAuthConfig(c.Request().Context(), db)
		if err != nil {
			slog.Error("error getting auth config", "error", err)
			return renderErrorPage(c, "Internal server error", http.StatusInternalServerError)
		}
		ssoPath := ""
		ssoName := ""
		if authConfig.EnableSSO {
			switch authConfig.SSOProvider {
			case "google":
				ssoName = "Google"
				ssoPath = "google"
			case "azureadv2":
				ssoName = "Microsoft"
				ssoPath = "azureadv2"
			case "oidc":
				ssoName = "Single-Sign-On"
				ssoPath = "openid-connect"
			default:
				ssoName = "Single-Sign-On"
				ssoPath = "openid-connect"
			}
		}
		return c.Render(http.StatusOK, "login", map[string]any{
			"EnableSSO":            authConfig.EnableSSO,
			"DisablePasswordLogin": authConfig.DisablePasswordLogin,
			"SSOName":              ssoName,
			"SSOPath":              ssoPath,
		})
	}
}

func loginForm(db *ent.Client, config *Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		type Form struct {
			Email    string `form:"email"`
			Password string `form:"password"`
		}
		authConfig, err := getAuthConfig(c.Request().Context(), db)
		if err != nil {
			slog.Error("error getting auth config", "error", err)
			return renderErrorPage(c, "Internal server error", http.StatusInternalServerError)
		}
		// Only enforced while SSO is on, so the setting can never lock every user out
		if authConfig.DisablePasswordLogin && authConfig.EnableSSO {
			loginFailures.Inc()
			slog.Warn("password login attempted while password login is disabled")
			return renderErrorPage(c, "Password login is disabled, sign in with single sign-on", http.StatusForbidden)
		}
		var form Form
		if err := c.Bind(&form); err != nil {
			return renderErrorPage(c, "Invalid form data, email and password are required", http.StatusUnauthorized)
		}
		form.Email = strings.TrimSpace(form.Email)
		form.Email = strings.ToLower(form.Email)
		u, err := db.User.Query().Where(user.EmailEQ(form.Email)).Only(c.Request().Context())
		if err != nil {
			loginFailures.Inc()
			slog.Warn("unknown user attempted to login", "email", form.Email)
			// Not written to the audit log: anyone can post made up addresses to this form
			return renderErrorPage(c, "Invalid email or password", http.StatusUnauthorized)
		}
		if compareHashAndPassword(u.EncryptedPassword, form.Password) != nil {
			loginFailures.Inc()
			slog.Warn("user entered invalid password", "email", form.Email)
			recordAudit(c, db, auditEntry{Action: "login.failed", TargetType: "user", TargetID: u.ID, TargetName: u.Email, ActorEmail: u.Email, ActorID: u.ID, Details: "Wrong password"})
			return renderErrorPage(c, "Invalid email or password", http.StatusUnauthorized)
		}
		slog.Info("user logged in", "email", form.Email)
		recordAudit(c, db, auditEntry{Action: "login", TargetType: "user", TargetID: u.ID, TargetName: u.Email, ActorEmail: u.Email, ActorID: u.ID, Details: "Signed in with a password"})
		loginSuccesses.Inc()
		return createNewSessionAndRedirect(c, takeLoginReturn(c), u)
	}
}

// getSession returns the request's session. A cookie that can't be decoded
// (signed with an old session key, from another Janus on the same host, or
// tampered with) is treated as no session: the store already hands back a
// fresh, empty session alongside the decode error, and saving it replaces the
// bad cookie.
func getSession(c echo.Context) (*sessions.Session, error) {
	s, err := session.Get(sessionName, c)
	if err != nil && s != nil {
		slog.Debug("ignoring unreadable session cookie", "error", err)
		return s, nil
	}
	return s, err
}

func destroySession(c echo.Context) error {
	s, err := getSession(c)
	if err != nil {
		slog.Error("error getting session", "error", err)
		return renderErrorPage(c, "Error getting session", http.StatusInternalServerError)
	}
	s.Options.MaxAge = -1
	s.Save(c.Request(), c.Response())
	return c.Redirect(http.StatusFound, "/login")
}

func createNewSessionAndRedirect(c echo.Context, path string, u *ent.User) error {
	s, err := getSession(c)
	if err != nil {
		slog.Error("error getting session when creating new session", "error", err)
		return renderErrorPage(c, "Error getting session", http.StatusInternalServerError)
	}
	globalRole := "user"
	if u.Admin == true {
		globalRole = "admin"
	}
	s.Options.MaxAge = 60 * 60 * 24 * 3
	s.Options.Path = "/"
	s.Options.Secure = true
	s.Options.HttpOnly = true
	s.Options.SameSite = http.SameSiteStrictMode
	s.Options.Domain = c.Request().Host
	s.Values["userID"] = u.ID
	s.Values["email"] = u.Email
	s.Values["globalRole"] = globalRole
	s.Save(c.Request(), c.Response())
	return c.Redirect(http.StatusFound, path)
}

// ssoEnabled reports whether single sign-on is currently switched on
func ssoEnabled(c echo.Context, db *ent.Client) (*ent.AuthConfig, bool) {
	authConfig, err := getAuthConfig(c.Request().Context(), db)
	if err != nil {
		slog.Error("error getting auth config", "error", err)
		return nil, false
	}
	return authConfig, authConfig.EnableSSO
}

// parseAllowedDomains splits the comma separated list of email domains allowed to sign in with Google
func parseAllowedDomains(raw string) []string {
	domains := []string{}
	for _, d := range strings.Split(raw, ",") {
		d = strings.ToLower(strings.TrimSpace(d))
		d = strings.TrimPrefix(d, "@")
		if d != "" {
			domains = append(domains, d)
		}
	}
	return domains
}

// isEmailDomainAllowed reports whether an email address belongs to one of the allowed domains.
// An empty list allows every domain.
func isEmailDomainAllowed(email string, allowedDomains []string) bool {
	if len(allowedDomains) == 0 {
		return true
	}
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	for _, d := range allowedDomains {
		if d == domain {
			return true
		}
	}
	return false
}

func startSSOAuth(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		if _, ok := ssoEnabled(c, db); !ok {
			return renderErrorPage(c, "Single sign-on is not enabled", http.StatusForbidden)
		}
		gothic.BeginAuthHandler(c.Response(), c.Request())
		return nil
	}
}

func completeSSOAuth(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		ctx := c.Request().Context()
		authConfig, ok := ssoEnabled(c, db)
		if !ok {
			return renderErrorPage(c, "Single sign-on is not enabled", http.StatusForbidden)
		}
		u, err := gothic.CompleteUserAuth(c.Response(), c.Request())
		if err != nil {
			slog.Error("error completing SSO auth", "error", err)
			return renderErrorPage(c, "Error completing SSO auth", http.StatusInternalServerError)
		}
		if strings.TrimSpace(u.Email) == "" {
			slog.Warn("SSO provider did not return an email address")
			return renderErrorPage(c, "Your single sign-on account has no email address", http.StatusForbidden)
		}
		if authConfig.SSOProvider == "google" && !isEmailDomainAllowed(u.Email, parseAllowedDomains(authConfig.GoogleAllowedDomains)) {
			loginFailures.Inc()
			slog.Warn("google sign-in from a domain that is not allowed", "email", u.Email)
			return renderErrorPage(c, "Your Google account's domain is not allowed to sign in", http.StatusForbidden)
		}
		existingUser, err := db.User.Query().WithProjectUsers().Where(user.EmailEqualFold(u.Email)).Only(ctx)
		if err != nil {
			// User does not exist, create a new user
			// Check if any users exist at all, if there are none this one will be an admin
			users, _ := db.User.Query().Count(ctx)
			isAdmin := false
			if users == 0 {
				isAdmin = true
			}
			usr, err := db.User.Create().
				SetEmail(strings.ToLower(u.Email)).
				SetAdmin(isAdmin).
				SetAPIKey(generateLongString()).
				SetCreatedAt(time.Now()).
				SetEncryptedPassword([]byte(generateLongString())).
				SetMustChangePassword(false).
				SetUpdatedAt(time.Now()).
				SetIsSSO(true).
				Save(ctx)
			if err != nil {
				slog.Error("failed to create user", "error", err)
				return renderErrorPage(c, "Failed to create user", http.StatusInternalServerError)
			}
			recordAudit(c, db, auditEntry{Action: "login", TargetType: "user", TargetID: usr.ID, TargetName: usr.Email, ActorEmail: usr.Email, ActorID: usr.ID, Details: "First sign in with single sign-on, account created"})
			return createNewSessionAndRedirect(c, takeLoginReturn(c), usr)
		}
		// Save the user to the session
		db.User.Update().Where(user.IDEQ(existingUser.ID)).SetIsSSO(true).Save(ctx)
		recordAudit(c, db, auditEntry{Action: "login", TargetType: "user", TargetID: existingUser.ID, TargetName: existingUser.Email, ActorEmail: existingUser.Email, ActorID: existingUser.ID, Details: "Signed in with single sign-on"})
		return createNewSessionAndRedirect(c, takeLoginReturn(c), existingUser)
	}
}

func wireSSOConnection(db *ent.Client, config *Config) error {
	authConfig, err := getAuthConfig(context.Background(), db)
	if err != nil {
		slog.Error("error getting auth config", "error", err)
		return err
	}
	// Start from nothing so a provider that was switched off or replaced stops working
	goth.ClearProviders()
	if authConfig.EnableSSO {
		switch authConfig.SSOProvider {
		case "google":
			goth.UseProviders(google.New(authConfig.SSOClientID, authConfig.SSOClientSecret, config.ServerURL+"/auth/google/callback", "email", "profile"))
			return nil
		case "azureadv2":
			goth.UseProviders(azureadv2.New(authConfig.SSOClientID, authConfig.SSOClientSecret, config.ServerURL+"/auth/azureadv2/callback", azureadv2.ProviderOptions{
				Scopes: []azureadv2.ScopeType{"User.Read"},
				Tenant: azureadv2.TenantType(authConfig.EntraTenantID),
			}))
			return nil
		case "oidc":
			open, err := openidConnect.New(authConfig.SSOClientID, authConfig.SSOClientSecret, config.ServerURL+"/auth/openid-connect/callback", authConfig.SSOAuthorizationURL, "email", "profile")
			if err != nil {
				return err
			}
			goth.UseProviders(open)
			return nil
		default:
			slog.Warn("unknown SSO provider", "provider", authConfig.SSOProvider)
			return errors.New("unknown SSO provider")
		}
	}
	return nil
}
