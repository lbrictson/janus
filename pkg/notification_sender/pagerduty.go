package notification_sender

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/lbrictson/janus/ent"
	"net/http"
)

// PagerDutyEvent represents the payload for triggering a PagerDuty event
type PagerDutyEvent struct {
	RoutingKey  string          `json:"routing_key"`
	EventAction string          `json:"event_action"`
	Payload     EventPayload    `json:"payload"`
	Links       []PagerDutyLink `json:"links,omitempty"`
}

// PagerDutyLink is a link shown on the incident
type PagerDutyLink struct {
	Href string `json:"href"`
	Text string `json:"text"`
}

// EventPayload represents the details of the incident
type EventPayload struct {
	Summary  string `json:"summary"`
	Source   string `json:"source"`
	Severity string `json:"severity"`
	// CustomDetails is shown on the incident: who started the run, how it ended and its last output
	CustomDetails map[string]any `json:"custom_details,omitempty"`
}

func SendPagerdutyNotification(input NewNotificationInput, config *ent.NotificationChannel) error {
	integrationKey := config.Config.PagerDutyToken
	details := map[string]any{
		"job":      input.JobName,
		"project":  input.ProjectName,
		"status":   string(input.JobStatus),
		"duration": input.JobDuration,
	}
	if startedBy := input.StartedBy(); startedBy != "" {
		details["triggered_by"] = startedBy
	}
	if input.CancelledBy != "" {
		details["cancelled_by"] = input.CancelledBy
	}
	if input.Finished() {
		details["exit_code"] = input.ExitCode
	}
	if input.OutputTail != "" {
		details["output_tail"] = input.OutputTail
	}
	// Define the event payload
	event := PagerDutyEvent{
		RoutingKey:  integrationKey,
		EventAction: "trigger",
		Payload: EventPayload{
			Summary:       fmt.Sprintf("%s in project %s : %s", input.JobName, input.ProjectName, input.JobStatus),
			Source:        "Janus",
			Severity:      "critical",
			CustomDetails: details,
		},
	}
	if input.CallbackURL != "" {
		event.Links = []PagerDutyLink{{Href: input.CallbackURL, Text: "Full output"}}
	}

	// Convert the event to JSON
	eventJSON, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to marshal JSON for pagerduty notification: %v", err)
	}

	// Send the event to PagerDuty
	resp, err := httpClient.Post(
		"https://events.pagerduty.com/v2/enqueue",
		"application/json",
		bytes.NewBuffer(eventJSON),
	)
	if err != nil {
		return fmt.Errorf("failed to send pagerduty notification: %v", err)
	}
	defer resp.Body.Close()

	// Check the response status
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("unexpected status code from pagerduty api: %v", resp.StatusCode)
	}
	return nil
}
