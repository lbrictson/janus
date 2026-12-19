package notification_sender

import (
	"crypto/tls"
	"fmt"
	"github.com/lbrictson/janus/ent"
	"github.com/matcornic/hermes/v2"
	"gopkg.in/gomail.v2"
	"strconv"
	"strings"
)

// SendEmailNotification emails a job status update. The SMTP server's certificate is
// verified unless skipTLSVerify is set.
func SendEmailNotification(input NewNotificationInput, config ent.SMTPConfig, toAddresses []string, serverURL string, brand string, skipTLSVerify bool) error {
	// Configure hermes by setting a theme and your product info
	status := fmt.Sprintf("%v", input.JobStatus)
	h := hermes.Hermes{
		// Optional Theme
		// Theme: new(Default)
		Product: hermes.Product{
			// Appears in header & footer of e-mails
			Name: brand,
			Link: serverURL,
		},
	}
	details := []hermes.Entry{
		{Key: "Job", Value: input.JobName},
		{Key: "Project", Value: input.ProjectName},
		{Key: "Status", Value: status},
	}
	if startedBy := input.StartedBy(); startedBy != "" {
		details = append(details, hermes.Entry{Key: "Triggered by", Value: startedBy})
	}
	if input.CancelledBy != "" {
		details = append(details, hermes.Entry{Key: "Cancelled by", Value: input.CancelledBy})
	}
	if input.JobStatus != STARTING {
		details = append(details, hermes.Entry{Key: "Duration", Value: input.JobDuration})
	}
	if input.Finished() {
		details = append(details, hermes.Entry{Key: "Exit code", Value: strconv.Itoa(input.ExitCode)})
	}
	// One row per line keeps the output's line breaks, which a paragraph would lose
	var outputTable hermes.Table
	if input.OutputTail != "" {
		for _, line := range strings.Split(input.OutputTail, "\n") {
			outputTable.Data = append(outputTable.Data, []hermes.Entry{{Key: "Last lines of output", Value: line}})
		}
	}

	email := hermes.Email{
		Body: hermes.Body{
			Name:       input.JobName,
			Intros:     nil,
			Greeting:   "Job status update:",
			Dictionary: details,
			Table:      outputTable,
			Actions: []hermes.Action{
				{
					Button: hermes.Button{
						Color: "#38bdf8", // Optional action button color
						Text:  "View Job Details",
						Link:  input.CallbackURL,
					},
				},
			},
			Signature: "Automated Email Status",
			Outros:    []string{},
		},
	}

	// Generate an HTML email with the provided contents (for modern clients)
	emailBody, err := h.GenerateHTML(email)
	if err != nil {
		return err
	}
	d := gomail.NewDialer(config.SMTPServer, config.SMTPPort, config.SMTPUsername, config.SMTPPassword)
	d.TLSConfig = &tls.Config{ServerName: config.SMTPServer, InsecureSkipVerify: skipTLSVerify}
	m := gomail.NewMessage()
	m.SetHeader("From", config.SMTPSender)
	m.SetHeader("To", toAddresses...)
	m.SetHeader("Subject", fmt.Sprintf("%v : %v in %v", input.JobStatus, input.JobName, input.ProjectName))
	m.SetBody("text/html", emailBody)
	err = d.DialAndSend(m)
	return err
}
