package pkg

import (
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/oauthgrant"
	"github.com/lbrictson/janus/ent/user"
)

func renderChangePasswordPage() echo.HandlerFunc {
	return func(c echo.Context) error {
		return c.Render(200, "change-password", nil)
	}
}

func renderAPIKeyViewPage(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, err := getSelf(c, db)
		if err != nil {
			return renderErrorPage(c, "failed to get user from session", http.StatusBadRequest)
		}
		return c.Render(200, "api-key", map[string]any{
			"APIKey": self.APIKey,
		})
	}
}

func formRegenerateAPIKey(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, err := getSelf(c, db)
		if err != nil {
			slog.Error("failed to get user from session", "error", err)
			return renderErrorPage(c, "failed to get user from session", http.StatusBadRequest)
		}
		newKey := generateLongString()
		slog.Info("self service API key regeneration completed", "user", self.Email)
		self.Update().SetAPIKey(newKey).SaveX(c.Request().Context())
		reloadAPIKeys(db)
		recordAudit(c, db, auditEntry{Action: "user.regenerate_api_key", TargetType: "user", TargetID: self.ID, TargetName: self.Email})
		return c.Render(200, "api-key", map[string]any{
			"APIKey":  newKey,
			"Success": "Successfully regenerated API key",
		})
	}
}

func formSelfSetNewPassword(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		type Form struct {
			NewPassword     string `form:"new_password"`
			CurrentPassword string `form:"current_password"`
			ConfirmPassword string `form:"confirm_password"`
		}
		f := new(Form)
		if err := c.Bind(f); err != nil {
			slog.Error("failed to bind form for password change", "error", err)
			return renderErrorPage(c, "failed to bind form", http.StatusBadRequest)
		}
		self, err := getSelf(c, db)
		if err != nil {
			slog.Error("failed to get user from session", "error", err)
			return renderErrorPage(c, "failed to get user from session", http.StatusBadRequest)
		}
		if f.NewPassword != f.ConfirmPassword {
			return c.Render(http.StatusBadRequest, "change-password", map[string]any{
				"Error": "New password and confirm password do not match",
			})
		}
		if err := compareHashAndPassword(self.EncryptedPassword, f.CurrentPassword); err != nil {
			return c.Render(http.StatusBadRequest, "change-password", map[string]any{
				"Error": "Current password is incorrect",
			})
		}
		if err := validatePassword(f.NewPassword); err != nil {
			return c.Render(http.StatusBadRequest, "change-password", map[string]any{
				"Error": err.Error(),
			})
		}
		h, err := hashAndSaltPassword(f.NewPassword)
		if err != nil {
			return renderErrorPage(c, "failed to hash new password", http.StatusInternalServerError)
		}
		slog.Info("self service password change completed", "user", self.Email)
		self.Update().SetEncryptedPassword(h).SaveX(c.Request().Context())
		recordAudit(c, db, auditEntry{Action: "user.change_password", TargetType: "user", TargetID: self.ID, TargetName: self.Email})
		return c.Render(http.StatusOK, "change-password", map[string]any{
			"Success": "Successfully changed password",
		})
	}
}

// connectedApp is one app a person has allowed to use Janus as them, as their Connected
// apps page lists it
type connectedApp struct {
	ID   int
	Name string
	// Origin is the web address the app is published at, empty for one that registered itself
	Origin      string
	ConnectedAt time.Time
	LastUsedAt  time.Time
}

// connectedAppsPageData lists the apps the signed in user has connected
func connectedAppsPageData(c echo.Context, db *ent.Client, config Config, self *ent.User) (map[string]any, error) {
	grants, err := db.OauthGrant.Query().
		Where(oauthgrant.HasUserWith(user.IDEQ(self.ID))).
		Order(ent.Desc(oauthgrant.FieldCreatedAt)).
		All(c.Request().Context())
	if err != nil {
		return nil, err
	}
	apps := make([]connectedApp, 0, len(grants))
	for _, g := range grants {
		app := connectedApp{ID: g.ID, Name: g.ClientName, ConnectedAt: g.CreatedAt, LastUsedAt: g.LastUsedAt}
		if isClientMetadataURL(g.ClientID) {
			if u, err := url.Parse(g.ClientID); err == nil {
				app.Origin = u.Host
			}
		}
		apps = append(apps, app)
	}
	return map[string]any{"Apps": apps, "MCPURL": mcpResourceURL(config)}, nil
}

func renderConnectedAppsPage(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, err := getSelf(c, db)
		if err != nil {
			return renderErrorPage(c, "failed to get user from session", http.StatusBadRequest)
		}
		data, err := connectedAppsPageData(c, db, config, self)
		if err != nil {
			slog.Error("failed to list connected apps", "error", err)
			return renderErrorPage(c, "Error getting connected apps", http.StatusInternalServerError)
		}
		return c.Render(http.StatusOK, "connected-apps", data)
	}
}

// formDisconnectApp takes away an app's access by deleting the grant its tokens belong to
func formDisconnectApp(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, err := getSelf(c, db)
		if err != nil {
			return renderErrorPage(c, "failed to get user from session", http.StatusBadRequest)
		}
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			return renderErrorPage(c, "Invalid app", http.StatusBadRequest)
		}
		ctx := c.Request().Context()
		// Looked up through its owner, nobody can disconnect somebody else's app
		grant, err := db.OauthGrant.Query().Where(oauthgrant.IDEQ(id), oauthgrant.HasUserWith(user.IDEQ(self.ID))).Only(ctx)
		if err != nil {
			return renderErrorPage(c, "That app is not connected", http.StatusNotFound)
		}
		if err := db.OauthGrant.DeleteOneID(grant.ID).Exec(ctx); err != nil {
			slog.Error("failed to disconnect app", "error", err)
			return renderErrorPage(c, "Error disconnecting app", http.StatusInternalServerError)
		}
		recordAudit(c, db, auditEntry{Action: "oauth.disconnect", TargetType: "app", TargetName: grant.ClientName})
		data, err := connectedAppsPageData(c, db, config, self)
		if err != nil {
			slog.Error("failed to list connected apps", "error", err)
			return renderErrorPage(c, "Error getting connected apps", http.StatusInternalServerError)
		}
		data["Success"] = "Disconnected " + grant.ClientName
		return c.Render(http.StatusOK, "connected-apps", data)
	}
}
