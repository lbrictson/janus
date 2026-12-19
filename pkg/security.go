package pkg

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/project"
	"github.com/lbrictson/janus/ent/projectuser"
	"github.com/lbrictson/janus/ent/user"
	"golang.org/x/crypto/bcrypt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
)

func hashAndSaltPassword(password string) ([]byte, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return h, err
}

func compareHashAndPassword(hashedPassword []byte, password string) error {
	return bcrypt.CompareHashAndPassword(hashedPassword, []byte(password))
}

const maxPasswordBytes = 72

func validatePassword(password string) error {
	if len(password) < 8 {
		return errors.New(fmt.Sprintf("password must be at least %v characters long", 8))
	}
	// bcrypt refuses anything longer than 72 bytes
	if len(password) > maxPasswordBytes {
		return errors.New(fmt.Sprintf("password must be at most %v characters long", maxPasswordBytes))
	}
	return nil
}

func generateLongString() string {
	return strings.Replace(fmt.Sprintf("%v%v%v%v", uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()), "-", "", -1)
}

var apiKeys = make(map[string]*ent.User)
var apiKeysLock = &sync.RWMutex{}

func reloadAPIKeys(db *ent.Client) error {
	apiKeysLock.Lock()
	apiKeys = make(map[string]*ent.User)
	allUsers, err := db.User.Query().WithProjectUsers().Where(user.APIKeyNEQ("")).All(context.Background())
	if err != nil {
		apiKeysLock.Unlock()
		return fmt.Errorf("failed to get users: %v", err)
	}
	for _, u := range allUsers {
		apiKeys[u.APIKey] = u
	}
	apiKeysLock.Unlock()
	return nil
}

func middlewareAPIAuthRequired(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		apiKey := c.Request().Header.Get("X-API-Key")
		if apiKey == "" {
			return c.JSON(http.StatusUnauthorized, APIError{ErrorMessage: "API key required"})
		}
		// Get the API key from the cache
		apiKeysLock.RLock()
		u, ok := apiKeys[apiKey]
		apiKeysLock.RUnlock()
		if !ok {
			return c.JSON(http.StatusUnauthorized, APIError{ErrorMessage: "Invalid API key"})
		}
		c.Set("userID", u.ID)
		c.Set("email", u.Email)
		if u.Admin {
			c.Set("globalRole", "admin")
		} else {
			c.Set("globalRole", "user")
		}
		return next(c)
	}
}

// middlewareAPIAdminRequired must run after middlewareAPIAuthRequired
func middlewareAPIAdminRequired(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if role, _ := c.Get("globalRole").(string); role != "admin" {
			return c.JSON(http.StatusForbidden, APIError{ErrorMessage: "Admin permissions required"})
		}
		return next(c)
	}
}

// contextKeyCurrentUser is where the logged in user is kept for the rest of the request
const contextKeyCurrentUser = "currentUser"

// middlewareMustBeLoggedIn only lets a request through when its session belongs to a user
// that still exists. The role comes from the database on every request, not from the cookie,
// so deleting or demoting a user takes effect straight away.
func middlewareMustBeLoggedIn(db *ent.Client) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			s, err := getSession(c)
			if err != nil {
				slog.Error("error getting session", "error", err)
				return c.Redirect(http.StatusFound, "/login")
			}
			userID, ok := s.Values["userID"].(int)
			if !ok {
				return c.Redirect(http.StatusFound, "/login")
			}
			u, err := db.User.Query().WithProjectUsers().Where(user.IDEQ(userID)).Only(c.Request().Context())
			if err != nil {
				if !ent.IsNotFound(err) {
					slog.Error("error loading session user", "error", err)
				}
				return c.Redirect(http.StatusFound, "/login")
			}
			globalRole := "user"
			if u.Admin {
				globalRole = "admin"
			}
			c.Set(contextKeyCurrentUser, u)
			c.Set("userID", u.ID)
			c.Set("email", u.Email)
			c.Set("globalRole", globalRole)
			return next(c)
		}
	}
}

func canUserEditProject(db *ent.Client, userID int, projectID int) bool {
	p, err := db.ProjectUser.Query().WithUser().WithProject().Where(projectuser.HasProjectWith(project.IDEQ(projectID)), projectuser.HasUserWith(user.IDEQ(userID))).All(context.Background())
	if err != nil {
		slog.Error("error getting project user", "error", err)
		return false
	}
	if len(p) == 0 {
		return false
	}
	if p[0].CanEdit {
		return true
	}
	return false
}

// canUserRunProject reports whether a user may start and cancel runs of a project's jobs.
// Every member of a project may, editing its jobs is what takes the edit permission.
func canUserRunProject(db *ent.Client, userID int, projectID int) bool {
	return canUserViewProject(db, userID, projectID)
}

func canUserViewProject(db *ent.Client, userID int, projectID int) bool {
	p, err := db.ProjectUser.Query().WithUser().WithProject().Where(projectuser.HasProjectWith(project.IDEQ(projectID)), projectuser.HasUserWith(user.IDEQ(userID))).All(context.Background())
	if err != nil {
		slog.Error("error getting project user", "error", err)
		return false
	}
	if len(p) == 0 {
		return false
	}
	return true
}

func middlewareAdminRequired(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		role, ok := c.Get("globalRole").(string)
		if !ok {
			return renderErrorPage(c, "Internal error, unable to determine user role", http.StatusInternalServerError)
		}
		if role != "admin" {
			return renderErrorPage(c, "You must be an admin to access this page", http.StatusForbidden)
		}
		return next(c)
	}
}
