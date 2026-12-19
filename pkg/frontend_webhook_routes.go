package pkg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/inboundwebhook"
	"github.com/lbrictson/janus/ent/job"
)

func renderWebooksView(db *ent.Client, config *Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		type FEWebhook struct {
			ID                int
			Key               string
			CreatedBy         string
			URL               string
			CreatedAtFriendly string
			JobLink           string
			JobName           string
			ProjectName       string
			RequireAPIKey     bool
			APIKey            string
		}
		webhooks, err := db.InboundWebhook.Query().WithJob().All(c.Request().Context())
		if err != nil {
			slog.Error("failed to get webhooks from database", "error", err)
			return renderErrorPage(c, "Error getting webhooks from database", http.StatusInternalServerError)
		}
		feWebhooks := make([]FEWebhook, len(webhooks))
		for i, w := range webhooks {
			apiKey := ""
			if w.APIKey != nil {
				apiKey = *w.APIKey
			}
			// A webhook whose job is gone is still listed so it can be deleted
			if w.Edges.Job == nil {
				feWebhooks[i] = FEWebhook{
					ID:                w.ID,
					Key:               w.Key,
					CreatedBy:         w.CreatedBy,
					URL:               fmt.Sprintf("%v/inbound-webhook/%v", config.ServerURL, w.Key),
					CreatedAtFriendly: w.CreatedAt.Format("2006-01-02 15:04:05"),
					JobLink:           "#",
					JobName:           "Deleted job",
					ProjectName:       "no longer exists",
					RequireAPIKey:     w.RequireAPIKey,
					APIKey:            apiKey,
				}
				continue
			}
			j, err := db.Job.Query().WithProject().Where(job.ID(w.Edges.Job.ID)).Only(c.Request().Context())
			if err != nil {
				slog.Error("failed to get job from database", "error", err)
				return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
			}
			feWebhooks[i] = FEWebhook{
				ID:                w.ID,
				Key:               w.Key,
				CreatedBy:         w.CreatedBy,
				URL:               fmt.Sprintf("%v/inbound-webhook/%v", config.ServerURL, w.Key),
				CreatedAtFriendly: w.CreatedAt.Format("2006-01-02 15:04:05"),
				JobLink:           fmt.Sprintf("/projects/%v/jobs/%v/history", j.Edges.Project.ID, j.ID),
				JobName:           j.Name,
				ProjectName:       j.Edges.Project.Name,
				RequireAPIKey:     w.RequireAPIKey,
				APIKey:            apiKey,
			}
		}

		// Check if we need to show a newly created webhook's API key
		newWebhookID := c.QueryParam("new_webhook_id")
		showAPIKey := c.QueryParam("show_api_key") == "true"
		var newWebhook *FEWebhook
		if newWebhookID != "" && showAPIKey {
			id, err := strconv.Atoi(newWebhookID)
			if err == nil {
				for i := range feWebhooks {
					if feWebhooks[i].ID == id {
						newWebhook = &feWebhooks[i]
						break
					}
				}
			}
		}

		return c.Render(200, "webhooks", map[string]interface{}{
			"Webhooks":   feWebhooks,
			"NewWebhook": newWebhook,
		})
	}
}

func renderNewWebhookView(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		jobs, err := db.Job.Query().WithProject().All(c.Request().Context())
		if err != nil {
			slog.Error("failed to get jobs from database", "error", err)
			return renderErrorPage(c, "Error getting jobs from database", http.StatusInternalServerError)
		}
		return c.Render(200, "new-webhook", map[string]interface{}{
			"Jobs": jobs,
		})
	}
}

func formNewWebhook(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		j := c.FormValue("job_id")
		jID, err := strconv.Atoi(j)
		if err != nil {
			slog.Error("failed to convert job ID to int", "error", err)
			return renderErrorPage(c, "Error converting job ID to int", http.StatusInternalServerError)
		}
		job, err := db.Job.Query().WithProject().Where(job.ID(jID)).Only(c.Request().Context())
		if err != nil {
			slog.Error("failed to get job from database", "error", err)
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}

		key := generateLongString() + generateLongString()
		requireAPIKey := c.FormValue("require_api_key") == "on"

		webhookCreate := db.InboundWebhook.Create().
			SetKey(key).
			SetCreatedBy(c.Get("email").(string)).
			SetJob(job).
			SetRequireAPIKey(requireAPIKey)

		var apiKey string
		if requireAPIKey {
			apiKey = generateLongString() + generateLongString()
			webhookCreate.SetAPIKey(apiKey)
		}

		webhook, err := webhookCreate.Save(c.Request().Context())
		if err != nil {
			slog.Error("failed to create webhook", "error", err)
			return renderErrorPage(c, "Error creating webhook", http.StatusInternalServerError)
		}
		recordAudit(c, db, auditEntry{Action: "webhook.create", TargetType: "job", TargetID: job.ID, TargetName: job.Name, Project: job.Edges.Project, Details: fmt.Sprintf("Created inbound webhook #%d, API key required: %t", webhook.ID, requireAPIKey)})

		// If API key was generated, show it to the user
		if requireAPIKey {
			return c.Redirect(302, fmt.Sprintf("/webhooks?new_webhook_id=%d&show_api_key=true", webhook.ID))
		}
		return c.Redirect(302, "/webhooks")
	}
}

func hookDeleteWebhook(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		id := c.Param("id")
		i, err := strconv.Atoi(id)
		if err != nil {
			slog.Error("failed to convert webhook ID to int", "error", err)
			return renderErrorPage(c, "Error converting webhook ID to int", http.StatusInternalServerError)
		}
		// Looked up first only so the audit log can say which job it triggered
		deleted, _ := db.InboundWebhook.Query().Where(inboundwebhook.ID(i)).WithJob(func(q *ent.JobQuery) { q.WithProject() }).Only(c.Request().Context())
		err = db.InboundWebhook.DeleteOneID(i).Exec(c.Request().Context())
		if err != nil {
			slog.Error("failed to delete webhook", "error", err)
			return renderErrorPage(c, "Error deleting webhook", http.StatusInternalServerError)
		}
		entry := auditEntry{Action: "webhook.delete", TargetType: "webhook", TargetID: i, Details: fmt.Sprintf("Deleted inbound webhook #%d", i)}
		if deleted != nil && deleted.Edges.Job != nil {
			entry.TargetType = "job"
			entry.TargetID = deleted.Edges.Job.ID
			entry.TargetName = deleted.Edges.Job.Name
			entry.Project = deleted.Edges.Job.Edges.Project
		}
		recordAudit(c, db, entry)
		return c.Redirect(302, "/webhooks")
	}
}

// maxWebhookPayloadBytes caps the request body a webhook accepts. The payload is handed to the
// job as an environment variable, and Linux refuses to start a process with one larger than 128KB.
const maxWebhookPayloadBytes = 100 * 1024

func handleIncomingJobWebhookTrigger(db *ent.Client, config *Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		key := c.Param("key")
		webhook, err := db.InboundWebhook.Query().WithJob().Where(inboundwebhook.Key(key)).Only(c.Request().Context())
		if err != nil {
			slog.Error("failed to get webhook from database", "error", err)
			return c.String(500, "invalid webhook parameter")
		}

		// Check API key if required
		if webhook.RequireAPIKey {
			providedAPIKey := c.Request().Header.Get("X-API-KEY")
			if providedAPIKey == "" {
				slog.Warn("webhook request missing required API key", "webhook_id", webhook.ID)
				return c.String(401, "API key required")
			}
			if webhook.APIKey == nil || providedAPIKey != *webhook.APIKey {
				slog.Warn("webhook request with invalid API key", "webhook_id", webhook.ID)
				return c.String(401, "Invalid API key")
			}
		}

		if webhook.Edges.Job == nil {
			slog.Warn("webhook request for a job that no longer exists", "webhook_id", webhook.ID)
			return c.String(http.StatusNotFound, "the job for this webhook no longer exists")
		}
		j, err := db.Job.Query().WithProject().Where(job.ID(webhook.Edges.Job.ID)).Only(c.Request().Context())
		if err != nil {
			slog.Error("failed to get job from database", "error", err)
			return c.String(500, "invalid webhook parameter")
		}
		if j.RequiresFileUpload {
			db.JobHistory.Create().
				SetJob(j).
				SetProject(j.Edges.Project).
				SetTrigger("Inbound Webhook").
				SetStatus("failed").
				SetCreatedAt(time.Now()).
				SetWasSuccessful(false).
				SetDurationMs(0).
				SetExitCode(0).
				SetTriggeredByEmail(webhook.CreatedBy).
				SetTriggeredByID(0).
				SetOutput("job requires file upload which cannot work with webhook triggers").
				Save(context.Background())
			return c.String(500, "job requires file upload")
		}
		doesItHaveAnArgumentWithoutAdefaultValue := false
		var argValues []JobRuntimeArg
		if c.Request().Method == "POST" {
			// Get the body of the request
			body, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, maxWebhookPayloadBytes))
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					return c.String(http.StatusRequestEntityTooLarge, fmt.Sprintf("webhook payload is larger than the %d byte limit", maxWebhookPayloadBytes))
				}
				slog.Error("failed to read body of request", "error", err)
				return c.String(500, "error reading body of request")
			}
			s := string(body)
			argValues = append(argValues, JobRuntimeArg{
				Name:  "WEBHOOK_PAYLOAD",
				Value: s,
			})
		}

		for _, arg := range j.Arguments {
			if arg.DefaultValue == "" {
				doesItHaveAnArgumentWithoutAdefaultValue = true
			} else {
				argValues = append(argValues, JobRuntimeArg{
					Name:      arg.Name,
					Value:     arg.DefaultValue,
					Sensitive: arg.Sensitive,
				})
			}
		}
		if doesItHaveAnArgumentWithoutAdefaultValue {
			db.JobHistory.Create().
				SetJob(j).
				SetProject(j.Edges.Project).
				SetTrigger("Inbound Webhook").
				SetStatus("failed").
				SetCreatedAt(time.Now()).
				SetWasSuccessful(false).
				SetDurationMs(0).
				SetExitCode(0).
				SetTriggeredByEmail("SYSTEM").
				SetTriggeredByID(0).
				SetOutput("job requires arguments to be passed in").
				Save(context.Background())
			return c.String(500, "job requires arguments that have no default value which is not supported by webhook triggers")
		}
		history, err := db.JobHistory.Create().
			SetJob(j).
			SetProject(j.Edges.Project).
			SetTrigger("Inbound Webhook").
			SetStatus("running").
			SetCreatedAt(time.Now()).
			SetWasSuccessful(false).
			SetDurationMs(0).
			SetExitCode(0).
			SetTriggeredByEmail("SYSTEM").
			SetTriggeredByID(0).
			Save(context.Background())
		if err != nil {
			slog.Error("error creating job history", "error", err)
			return renderErrorPage(c, "Error creating job history", http.StatusInternalServerError)
		}
		go runJob(db, j, history, argValues, nil, *config)
		return c.String(http.StatusOK, fmt.Sprintf("%v/projects/%v/jobs/%v/run/%v", config.ServerURL, j.Edges.Project.ID, j.ID, history.ID))
	}
}
