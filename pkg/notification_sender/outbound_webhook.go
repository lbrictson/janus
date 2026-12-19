package notification_sender

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

type OutboundWebhookPayload struct {
	JobName       string
	JobID         int
	ProjectName   string
	JobStatus     NotificationStatus
	JobDurationMS string
	HistoryLink   string
	RunID         int
	// Trigger is how the run was started: Web UI, API, Scheduler or Inbound Webhook
	Trigger     string
	TriggeredBy string
	ExitCode    int
	// OutputTail is the last lines of output of a run that failed or was cancelled
	OutputTail  string `json:",omitempty"`
	CancelledBy string `json:",omitempty"`
}

func SendOutboundWebhookNotification(input NewNotificationInput, webhookURL string, headers map[string]string) error {
	payload := OutboundWebhookPayload{
		JobName:       input.JobName,
		JobID:         input.JobID,
		ProjectName:   input.ProjectName,
		JobStatus:     input.JobStatus,
		JobDurationMS: input.JobDuration,
		HistoryLink:   input.CallbackURL,
		RunID:         input.RunID,
		Trigger:       input.Trigger,
		TriggeredBy:   input.TriggeredBy,
		ExitCode:      input.ExitCode,
		OutputTail:    input.OutputTail,
		CancelledBy:   input.CancelledBy,
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", webhookURL, bytes.NewBuffer(payloadBytes))
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 && resp.StatusCode != 200 {
		return fmt.Errorf("unexpected status code when sending outbound webhook: %v", resp.StatusCode)
	}
	return nil
}
