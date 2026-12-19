package notification_sender

import (
	"net/http"
	"strings"
	"time"
)

// sendTimeout bounds how long a single notification may take. Notifications are sent
// from the job runner, so an endpoint that never answers must not hold a job up.
const sendTimeout = 15 * time.Second

var httpClient = &http.Client{Timeout: sendTimeout}

const codeFence = "```"

// codeBlock quotes job output as a chat code block. A fence inside the output is
// swapped for quotes so it cannot close the block early.
func codeBlock(output string) string {
	return codeFence + "\n" + strings.ReplaceAll(output, codeFence, strings.Repeat("'", 3)) + "\n" + codeFence
}
