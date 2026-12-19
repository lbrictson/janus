package notification_sender

type NotificationStatus string

const (
	SUCCESS   = NotificationStatus("Success")
	FAILURE   = NotificationStatus("Failure")
	CANCELLED = NotificationStatus("Cancelled")
	STARTING  = NotificationStatus("Starting")
	TESTING   = NotificationStatus("Testing")
)

// NewNotificationInput is everything a notification can say about a run
type NewNotificationInput struct {
	JobName     string             `json:"job_name"`
	JobID       int                `json:"job_id"`
	ProjectName string             `json:"project_name"`
	RunID       int                `json:"run_id"`
	JobStatus   NotificationStatus `json:"job_status"`
	JobDuration string             `json:"job_duration"`
	CallbackURL string             `json:"callback_url"`
	// Trigger is how the run was started: Web UI, API, Scheduler or Inbound Webhook
	Trigger string `json:"trigger"`
	// TriggeredBy is the person who started the run, or SYSTEM
	TriggeredBy string `json:"triggered_by"`
	ExitCode    int    `json:"exit_code"`
	// OutputTail is the last lines of the run's output. Only set for runs that failed or were cancelled.
	OutputTail string `json:"output_tail,omitempty"`
	// CancelledBy is the person who stopped the run, when it was cancelled
	CancelledBy string `json:"cancelled_by,omitempty"`
}

// Finished reports whether the notification is about a run that has ended
func (i NewNotificationInput) Finished() bool {
	return i.JobStatus == SUCCESS || i.JobStatus == FAILURE || i.JobStatus == CANCELLED
}

// StartedBy describes who or what started the run, for example "pat@example.com via Web UI"
func (i NewNotificationInput) StartedBy() string {
	switch {
	case i.TriggeredBy != "" && i.Trigger != "":
		return i.TriggeredBy + " via " + i.Trigger
	case i.TriggeredBy != "":
		return i.TriggeredBy
	default:
		return i.Trigger
	}
}
