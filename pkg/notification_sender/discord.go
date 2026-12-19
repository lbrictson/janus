package notification_sender

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

type DiscordPayload struct {
	Content string `json:"content"`
}

func SendDiscordNotification(input NewNotificationInput, webhookURL string) error {
	payload := DiscordPayload{
		Content: fmt.Sprintf("%s in project %s : %s\nFull Output: %v\nStatus: %v", input.JobName, input.ProjectName, input.JobStatus, input.CallbackURL, input.JobStatus),
	}
	if startedBy := input.StartedBy(); startedBy != "" {
		payload.Content += fmt.Sprintf("\nTriggered by: %v", startedBy)
	}
	if input.CancelledBy != "" {
		payload.Content += fmt.Sprintf("\nCancelled by: %v", input.CancelledBy)
	}
	if input.JobStatus != STARTING {
		payload.Content += fmt.Sprintf("\nDuration: %v", input.JobDuration)
	}
	if input.Finished() {
		payload.Content += fmt.Sprintf("\nExit code: %v", input.ExitCode)
	}
	if input.OutputTail != "" {
		payload.Content += "\nLast lines of output:\n" + codeBlock(input.OutputTail)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", webhookURL, bytes.NewBuffer(payloadBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		return fmt.Errorf("unexpected status code: %v", resp.StatusCode)
	}
	return nil
}
