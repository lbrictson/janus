package pkg

import (
	"fmt"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/project"
	"github.com/lbrictson/janus/ent/projectuser"
	"github.com/lbrictson/janus/ent/user"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

func renderUsersPage(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		type FrontendUserData struct {
			ID           int
			Email        string
			Role         string
			ProjectCount int
			IsSSO        bool
		}
		users, err := db.User.Query().Order(ent.Desc(user.FieldEmail)).All(c.Request().Context())
		if err != nil {
			slog.Error("failed to query users for users page", "error", err)
			return renderErrorPage(c, "failed to query users", http.StatusInternalServerError)
		}
		frontendUsers := make([]FrontendUserData, len(users))
		for i, u := range users {
			role := "User"
			if u.Admin {
				role = "Admin"
			}
			frontendUsers[i] = FrontendUserData{
				ID:           u.ID,
				Email:        u.Email,
				Role:         role,
				ProjectCount: 0,
				IsSSO:        u.IsSSO,
			}
		}
		wg := sync.WaitGroup{}
		for i := range frontendUsers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, count, err := getUserProjectPermissions(db, frontendUsers[i].ID)
				if err != nil {
					slog.Error("failed to get user permissions", "error", err)
					return
				}
				frontendUsers[i].ProjectCount = count
			}(i)
		}
		wg.Wait()
		return c.Render(http.StatusOK, "users", map[string]any{
			"Users": frontendUsers,
		})
	}
}

// editUserPageData gathers everything the edit user page shows. extra is merged in, for
// example a success or error message from a form on that page.
func editUserPageData(c echo.Context, db *ent.Client, id int, extra map[string]any) (map[string]any, error) {
	u, err := db.User.Query().WithProjectUsers().Where(user.ID(id)).Only(c.Request().Context())
	if err != nil {
		return nil, err
	}
	type ProjectData struct {
		ID     int
		Name   string
		Access string
	}
	projects, err := db.Project.Query().Order(ent.Desc(project.FieldName)).All(c.Request().Context())
	if err != nil {
		return nil, err
	}
	userPermissions, _, err := getUserProjectPermissions(db, id)
	if err != nil {
		return nil, err
	}
	projectData := make([]ProjectData, len(projects))
	for i, p := range projects {
		projectData[i] = ProjectData{
			ID:     p.ID,
			Name:   p.Name,
			Access: "None",
		}
		if access, ok := userPermissions[p.ID]; ok {
			projectData[i].Access = access
		}
	}
	data := map[string]any{
		"User":     u,
		"Projects": projectData,
	}
	for k, v := range extra {
		data[k] = v
	}
	return data, nil
}

// renderEditUser renders the edit user page with the user's current state
func renderEditUser(c echo.Context, db *ent.Client, id int, status int, extra map[string]any) error {
	data, err := editUserPageData(c, db, id, extra)
	if err != nil {
		slog.Error("failed to load user for edit page", "error", err)
		return renderErrorPage(c, "failed to query user", http.StatusInternalServerError)
	}
	return c.Render(status, "edit-user", data)
}

func renderEditUserPage(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			slog.Error("failed to parse user id", "error", err)
			return renderErrorPage(c, "failed to parse user id", http.StatusBadRequest)
		}
		return renderEditUser(c, db, id, http.StatusOK, nil)
	}
}

func formAdminEditUserSetNewPassword(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			slog.Error("failed to parse user id", "error", err)
			return renderErrorPage(c, "failed to parse user id", http.StatusBadRequest)
		}
		target, err := db.User.Query().Where(user.ID(id)).Only(c.Request().Context())
		if err != nil {
			slog.Error("failed to query user for password reset", "error", err)
			return renderErrorPage(c, "failed to query user", http.StatusInternalServerError)
		}
		type Form struct {
			Password        string `form:"new_password"`
			ConfirmPassword string `form:"confirm_password"`
		}
		form := new(Form)
		if err := c.Bind(form); err != nil {
			slog.Error("failed to bind form", "error", err)
			return renderErrorPage(c, "failed to bind form", http.StatusBadRequest)
		}
		if form.Password != form.ConfirmPassword {
			return renderEditUser(c, db, id, http.StatusBadRequest, map[string]any{"Error": "Passwords do not match"})
		}
		if err := validatePassword(form.Password); err != nil {
			return renderEditUser(c, db, id, http.StatusBadRequest, map[string]any{"Error": "Password does not meet requirements: " + err.Error()})
		}
		hashedPassword, err := hashAndSaltPassword(form.Password)
		if err != nil {
			slog.Error("failed to hash password", "error", err)
			return renderErrorPage(c, "failed to hash password", http.StatusInternalServerError)
		}
		_, err = db.User.Update().Where(user.ID(id)).SetEncryptedPassword(hashedPassword).Save(c.Request().Context())
		if err != nil {
			slog.Error("failed to update user password", "error", err)
			return renderErrorPage(c, "failed to update user password", http.StatusInternalServerError)
		}
		slog.Info("admin updated user password", "user_id", id, "admin_id", c.Get("userID"))
		recordAudit(c, db, auditEntry{Action: "user.set_password", TargetType: "user", TargetID: id, TargetName: target.Email})
		return renderEditUser(c, db, id, http.StatusOK, map[string]any{"Success": "Password updated"})
	}
}

func formAdminSetUserRole(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			slog.Error("failed to parse user id", "error", err)
			return renderErrorPage(c, "failed to parse user id", http.StatusBadRequest)
		}
		target, err := db.User.Query().Where(user.ID(id)).Only(c.Request().Context())
		if err != nil {
			slog.Error("failed to query user for role change", "error", err)
			return renderErrorPage(c, "failed to query user", http.StatusInternalServerError)
		}
		type Form struct {
			Role string `form:"role"`
		}
		form := new(Form)
		if err := c.Bind(form); err != nil {
			slog.Error("failed to bind form", "error", err)
			return renderErrorPage(c, "failed to bind form", http.StatusBadRequest)
		}
		role := false
		if form.Role == "admin" {
			role = true
		}
		_, err = db.User.Update().Where(user.ID(id)).SetAdmin(role).Save(c.Request().Context())
		if err != nil {
			slog.Error("failed to update user role", "error", err)
			return renderErrorPage(c, "failed to update user role", http.StatusInternalServerError)
		}
		slog.Info("admin updated user role", "user_id", id, "admin_id", c.Get("userID"))
		roleName := "user"
		if role {
			roleName = "admin"
		}
		recordAudit(c, db, auditEntry{Action: "user.set_role", TargetType: "user", TargetID: id, TargetName: target.Email, Details: "Role set to " + roleName})
		reloadAPIKeys(db)
		return renderEditUser(c, db, id, http.StatusOK, map[string]any{"Success": "Role updated"})
	}
}

func renderCreateUserPage(c echo.Context) error {
	return c.Render(http.StatusOK, "new-user", nil)
}

func formCreateNewUser(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		type Form struct {
			Email    string `form:"email"`
			Password string `form:"password"`
			Role     string `form:"role"`
		}
		form := new(Form)
		if err := c.Bind(form); err != nil {
			slog.Error("failed to bind form", "error", err)
			return renderErrorPage(c, "failed to bind form", http.StatusBadRequest)
		}
		// Emails are looked up lower-cased at sign-in, so they have to be stored that way
		form.Email = strings.ToLower(strings.TrimSpace(form.Email))
		if form.Email == "" {
			return c.Render(http.StatusBadRequest, "new-user", map[string]any{
				"Error": "Email is required",
			})
		}
		if err := validatePassword(form.Password); err != nil {
			return c.Render(http.StatusBadRequest, "new-user", map[string]any{
				"Error": "Password does not meet requirements: " + err.Error(),
			})
		}
		hashedPassword, err := hashAndSaltPassword(form.Password)
		if err != nil {
			slog.Error("failed to hash password", "error", err)
			return renderErrorPage(c, "failed to hash password", http.StatusInternalServerError)
		}
		isAdmin := false
		if form.Role == "admin" {
			isAdmin = true
		}
		created, err := db.User.Create().
			SetEmail(form.Email).
			SetEncryptedPassword(hashedPassword).
			SetAdmin(isAdmin).
			SetAPIKey(generateLongString()).
			Save(c.Request().Context())
		if err != nil {
			slog.Error("failed to create user", "error", err)
			return renderErrorPage(c, "failed to create user", http.StatusInternalServerError)
		}
		slog.Info("admin created new user", "email", form.Email, "admin_id", c.Get("userID"))
		createdRole := "user"
		if isAdmin {
			createdRole = "admin"
		}
		recordAudit(c, db, auditEntry{Action: "user.create", TargetType: "user", TargetID: created.ID, TargetName: created.Email, Details: "Role " + createdRole})
		reloadAPIKeys(db)
		return c.Redirect(http.StatusSeeOther, "/users")
	}
}

func formDeleteUser(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			slog.Error("failed to parse user id", "error", err)
			return renderErrorPage(c, "failed to parse user id", http.StatusBadRequest)
		}
		// Looked up first only so the audit log can name them
		deletedEmail := ""
		if existing, getErr := db.User.Get(c.Request().Context(), id); getErr == nil {
			deletedEmail = existing.Email
		}
		_, err = db.User.Delete().Where(user.ID(id)).Exec(c.Request().Context())
		if err != nil {
			slog.Error("failed to delete user", "error", err)
			return renderErrorPage(c, "failed to delete user", http.StatusInternalServerError)
		}
		recordAudit(c, db, auditEntry{Action: "user.delete", TargetType: "user", TargetID: id, TargetName: deletedEmail})
		slog.Info("admin deleted user", "user_id", id, "admin_id", c.Get("userID"))
		reloadAPIKeys(db)
		return c.Redirect(http.StatusSeeOther, "/users")
	}
}

func formUpdateUserPermissions(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			slog.Error("failed to parse user id", "error", err)
			return renderErrorPage(c, "failed to parse user id", http.StatusBadRequest)
		}
		allProjects, err := db.Project.Query().All(c.Request().Context())
		if err != nil {
			slog.Error("failed to query projects", "error", err)
			return renderErrorPage(c, "failed to query projects", http.StatusInternalServerError)
		}
		userPermissions, _, err := getUserProjectPermissions(db, id)
		if err != nil {
			slog.Error("failed to get user permissions", "error", err)
			return renderErrorPage(c, "failed to get user permissions", http.StatusInternalServerError)
		}
		targetEmail := ""
		if target, getErr := db.User.Get(c.Request().Context(), id); getErr == nil {
			targetEmail = target.Email
		}
		for _, p := range allProjects {
			access := c.FormValue(strconv.Itoa(p.ID))
			// A project the form said nothing about keeps the access it has
			if access != "None" && access != "View" && access != "Edit" {
				continue
			}
			// Only a change is worth an audit entry, the form posts every project every time
			if access != userPermissions[p.ID] {
				recordAudit(c, db, auditEntry{Action: "user.set_project_access", TargetType: "user", TargetID: id, TargetName: targetEmail, Project: p, Details: fmt.Sprintf("Access changed from %s to %s", projectAccessLabel(userPermissions[p.ID]), projectAccessLabel(access))})
			}
			if access == "None" {
				db.ProjectUser.Delete().Where(projectuser.HasUserWith(user.IDEQ(id)), projectuser.HasProjectWith(project.IDEQ(p.ID))).Exec(c.Request().Context())
				continue
			}
			if userPermissions[p.ID] != "None" {
				_, err = db.ProjectUser.Update().Where(projectuser.HasUserWith(user.IDEQ(id)), projectuser.HasProjectWith(project.IDEQ(p.ID))).SetCanEdit(access == "Edit").Save(c.Request().Context())
				if err != nil {
					slog.Error("failed to update project user", "error", err)
					return renderErrorPage(c, "failed to update project user", http.StatusInternalServerError)
				}
				continue
			}
			_, err = db.ProjectUser.Create().
				SetProjectID(p.ID).
				SetUserID(id).
				SetCanEdit(access == "Edit").
				Save(c.Request().Context())
			if err != nil {
				slog.Error("failed to create project user", "error", err)
				return renderErrorPage(c, "failed to create project user", http.StatusInternalServerError)
			}
		}
		reloadAPIKeys(db)
		slog.Info("admin updated user permissions", "user_id", id, "admin_id", c.Get("userID"))
		return c.Redirect(http.StatusSeeOther, "/users")
	}
}

// projectAccessLabel names a project access level the way the edit user page does
func projectAccessLabel(access string) string {
	switch access {
	case "Edit":
		return "edit jobs"
	case "View":
		return "run jobs"
	default:
		return "no access"
	}
}
