package salesforce

import "fmt"

// maxErrorBody keeps an error message small; long Salesforce error text is cut.
const maxErrorBody = 300

// APIError is a non-2xx answer from the Salesforce API.
type APIError struct {
	Status int
	Body   string
}

// Error implements error.
func (e *APIError) Error() string {
	msg := fmt.Sprintf("salesforce api: status %d", e.Status)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

func truncate(s string) string {
	if len(s) > maxErrorBody {
		return s[:maxErrorBody]
	}
	return s
}
