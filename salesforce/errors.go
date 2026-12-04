package salesforce

import (
	"encoding/json"
	"fmt"
)

// maxErrorBody keeps an error message small; long Salesforce error text is cut.
const maxErrorBody = 300

// APIError is a non-2xx answer from the Salesforce API.
type APIError struct {
	Status  int
	Body    string
	Message string   // Salesforce's own explanation, when it gave one
	Code    string   // Salesforce's own error code, e.g. FIELD_INTEGRITY_EXCEPTION
	Fields  []string // the fields it is about
}

// newAPIError reads Salesforce's error list, [{"message","errorCode","fields"}], when
// the body is one.
func newAPIError(status int, body []byte) *APIError {
	e := &APIError{Status: status, Body: truncate(string(body))}
	var list []struct {
		Message string   `json:"message"`
		Code    string   `json:"errorCode"`
		Fields  []string `json:"fields"`
	}
	if json.Unmarshal(body, &list) == nil && len(list) > 0 {
		e.Message, e.Code, e.Fields = truncate(list[0].Message), list[0].Code, list[0].Fields
	}
	return e
}

// Error implements error. People read it in the activity list, so Salesforce's own
// sentence is preferred to the raw answer.
func (e *APIError) Error() string {
	if e.Message != "" {
		return "Salesforce said: " + e.Message
	}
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
