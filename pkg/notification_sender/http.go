package notification_sender

import (
	"net/http"
	"time"
)

// sendTimeout bounds how long a single notification may take. Notifications are sent
// from the job runner, so an endpoint that never answers must not hold a job up.
const sendTimeout = 15 * time.Second

var httpClient = &http.Client{Timeout: sendTimeout}
