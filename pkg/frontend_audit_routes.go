package pkg

import (
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/audit"
	"github.com/lbrictson/janus/ent/predicate"
)

// auditPageSize is how many entries the audit log shows per page
const auditPageSize = 50

// auditActionLabels gives every recorded action a plain description. It is also the
// list of actions the audit log can be filtered by.
var auditActionLabels = map[string]string{
	"login":                        "Signed in",
	"login.failed":                 "Failed sign in",
	"job.run":                      "Ran job",
	"run.cancel":                   "Cancelled run",
	"job.create":                   "Created job",
	"job.edit":                     "Edited job",
	"job.delete":                   "Deleted job",
	"job.restore_version":          "Restored job version",
	"project.create":               "Created project",
	"project.edit":                 "Edited project",
	"project.delete":               "Deleted project",
	"secret.create":                "Added secret",
	"secret.delete":                "Deleted secret",
	"webhook.create":               "Created webhook",
	"webhook.delete":               "Deleted webhook",
	"notification_channel.create":  "Created notification channel",
	"notification_channel.edit":    "Edited notification channel",
	"notification_channel.enable":  "Enabled notification channel",
	"notification_channel.disable": "Disabled notification channel",
	"notification_channel.delete":  "Deleted notification channel",
	"user.create":                  "Created user",
	"user.delete":                  "Deleted user",
	"user.set_role":                "Changed user role",
	"user.set_password":            "Reset user password",
	"user.set_project_access":      "Changed project access",
	"user.change_password":         "Changed own password",
	"user.regenerate_api_key":      "Regenerated API key",
	"oauth.connect":                "Connected app",
	"oauth.disconnect":             "Disconnected app",
	"settings.data_retention":      "Changed data retention",
	"settings.smtp":                "Changed email settings",
	"settings.jobs":                "Changed job settings",
	"settings.security":            "Changed security settings",
}

// auditActionLabel describes an action, falling back to its name for one it does not know
func auditActionLabel(action string) string {
	if label, ok := auditActionLabels[action]; ok {
		return label
	}
	return action
}

// auditFilters is what the audit log page can be narrowed down by
type auditFilters struct {
	Actor  string
	Action string
	Search string
	From   string
	To     string
}

// auditFiltersFromQuery reads the filters from the page's query string
func auditFiltersFromQuery(q url.Values) auditFilters {
	return auditFilters{
		Actor:  strings.TrimSpace(q.Get("actor")),
		Action: strings.TrimSpace(q.Get("action")),
		Search: strings.TrimSpace(q.Get("q")),
		From:   strings.TrimSpace(q.Get("from")),
		To:     strings.TrimSpace(q.Get("to")),
	}
}

// auditPageURL links to a page of the audit log with the filters kept
func auditPageURL(f auditFilters, page int) string {
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	set := func(key string, value string) {
		if value != "" {
			q.Set(key, value)
		}
	}
	set("actor", f.Actor)
	set("action", f.Action)
	set("q", f.Search)
	set("from", f.From)
	set("to", f.To)
	return "/audit?" + q.Encode()
}

func (f auditFilters) active() bool {
	return f != auditFilters{}
}

// predicates turns the filters into database conditions. Dates are whole days in the
// server's time zone, a date that cannot be read is ignored.
func (f auditFilters) predicates() []predicate.Audit {
	where := []predicate.Audit{}
	if f.Actor != "" {
		where = append(where, audit.ActorEmailContainsFold(f.Actor))
	}
	if f.Action != "" {
		where = append(where, audit.ActionEQ(f.Action))
	}
	if f.Search != "" {
		where = append(where, audit.Or(
			audit.TargetNameContainsFold(f.Search),
			audit.ProjectNameContainsFold(f.Search),
			audit.DetailsContainsFold(f.Search),
		))
	}
	if from, err := time.ParseInLocation("2006-01-02", f.From, time.Local); err == nil {
		where = append(where, audit.CreatedAtGTE(from))
	}
	if to, err := time.ParseInLocation("2006-01-02", f.To, time.Local); err == nil {
		where = append(where, audit.CreatedAtLT(to.AddDate(0, 0, 1)))
	}
	return where
}

func renderAuditPage(db *ent.Client) echo.HandlerFunc {
	type entry struct {
		*ent.Audit
		ActionLabel string
	}
	type actionOption struct {
		Value string
		Label string
	}
	// The same on every request, so worked out once: the actions in the order of their labels
	actionOptions := make([]actionOption, 0, len(auditActionLabels))
	for value, label := range auditActionLabels {
		actionOptions = append(actionOptions, actionOption{Value: value, Label: label})
	}
	sort.Slice(actionOptions, func(a, b int) bool { return actionOptions[a].Label < actionOptions[b].Label })
	return func(c echo.Context) error {
		ctx := c.Request().Context()
		filters := auditFiltersFromQuery(c.QueryParams())
		where := filters.predicates()
		total, err := db.Audit.Query().Where(where...).Count(ctx)
		if err != nil {
			slog.Error("error counting audit log entries", "error", err)
			return renderErrorPage(c, "Error reading the audit log", http.StatusInternalServerError)
		}
		totalPages := (total + auditPageSize - 1) / auditPageSize
		page := 1
		if p, err := strconv.Atoi(c.QueryParam("page")); err == nil && p > 0 {
			page = p
		}
		if totalPages > 0 && page > totalPages {
			page = totalPages
		}
		offset := (page - 1) * auditPageSize
		rows, err := db.Audit.Query().
			Where(where...).
			Order(ent.Desc(audit.FieldCreatedAt), ent.Desc(audit.FieldID)).
			Limit(auditPageSize).
			Offset(offset).
			All(ctx)
		if err != nil {
			slog.Error("error reading audit log entries", "error", err)
			return renderErrorPage(c, "Error reading the audit log", http.StatusInternalServerError)
		}
		entries := make([]entry, len(rows))
		for i, row := range rows {
			entries[i] = entry{Audit: row, ActionLabel: auditActionLabel(row.Action)}
		}
		first := 0
		if total > 0 {
			first = offset + 1
		}
		return c.Render(http.StatusOK, "audit", map[string]any{
			"Entries":       entries,
			"Filters":       filters,
			"FiltersActive": filters.active(),
			"PrevURL":       auditPageURL(filters, page-1),
			"NextURL":       auditPageURL(filters, page+1),
			"Actions":       actionOptions,
			"Page":          page,
			"TotalPages":    totalPages,
			"Total":         total,
			"First":         first,
			"Last":          offset + len(rows),
			"HasPrev":       page > 1,
			"HasNext":       page < totalPages,
		})
	}
}
