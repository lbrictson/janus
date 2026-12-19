package pkg

import (
	"context"
	"log/slog"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
)

// auditEntry describes one thing somebody did. The acting user, how the request came in
// and where it came from are read from the request by recordAudit.
type auditEntry struct {
	// Action names what happened as thing.verb, for example job.run
	Action     string
	TargetType string
	TargetID   int
	TargetName string
	// Project the target belongs to, when it belongs to one
	Project *ent.Project
	// Details is a short plain sentence with whatever else is worth knowing.
	// Never put a secret, password or sensitive argument value in it.
	Details string
	// ActorEmail overrides the signed in user, for actions taken before anyone is signed in
	ActorEmail string
	ActorID    int
}

// auditActor is who did something and how their request reached Janus
type auditActor struct {
	Email string
	ID    int
	// Source is web, api or mcp
	Source string
	IP     string
	// App names the MCP client the request came through, when it came through one that
	// signed in with OAuth
	App string
}

// recordAudit writes an entry to the audit log. Failing to write one is logged and
// otherwise ignored: the action it describes has already happened.
func recordAudit(c echo.Context, db *ent.Client, entry auditEntry) {
	actor := auditActor{Email: entry.ActorEmail, ID: entry.ActorID, Source: "web"}
	if actor.Email == "" {
		actor.Email, _ = c.Get("email").(string)
		actor.ID, _ = c.Get("userID").(int)
	}
	if c.Request() != nil {
		if c.Request().URL != nil && strings.HasPrefix(c.Request().URL.Path, "/api/") {
			actor.Source = "api"
		}
		actor.IP = c.RealIP()
	}
	recordAuditAs(db, actor, entry)
}

// recordAuditAs is recordAudit for code that has no echo.Context to read the actor from,
// such as an MCP tool
func recordAuditAs(db *ent.Client, actor auditActor, entry auditEntry) {
	details := entry.Details
	if actor.App != "" {
		if details != "" {
			details += ". "
		}
		details += "Through " + actor.App
	}
	create := db.Audit.Create().
		SetActorEmail(actor.Email).
		SetActorID(actor.ID).
		SetSource(actor.Source).
		SetAction(entry.Action).
		SetTargetType(entry.TargetType).
		SetTargetID(entry.TargetID).
		SetTargetName(entry.TargetName).
		SetDetails(details).
		SetIPAddress(actor.IP)
	if entry.Project != nil {
		create = create.SetProjectID(entry.Project.ID).SetProjectName(entry.Project.Name)
	}
	// Not the request's context: the entry must be written even if the browser has gone away
	if _, err := create.Save(context.Background()); err != nil {
		slog.Error("failed to write audit log entry", "action", entry.Action, "error", err)
	}
}
