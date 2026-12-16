package contabo

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ErrInvalidCredentials means Contabo refused the client ID, secret, API user
// or API password. Retrying will not help until the credentials are fixed.
var ErrInvalidCredentials = errors.New("contabo: credentials were rejected")

// APIError is a non-2xx answer from the Contabo API.
type APIError struct {
	Operation  string
	StatusCode int
	// Code is the machine-readable error code of the load balancer API,
	// for example LB_LIMIT_REACHED. Other parts of the API send no code.
	Code      string
	Message   string
	RequestID string
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	if e.Code != "" {
		return fmt.Sprintf("contabo %s: HTTP %d %s: %s (x-request-id %s)", e.Operation, e.StatusCode, e.Code, msg, e.RequestID)
	}
	return fmt.Sprintf("contabo %s: HTTP %d: %s (x-request-id %s)", e.Operation, e.StatusCode, msg, e.RequestID)
}

// Temporary reports whether the same request may succeed later.
func (e *APIError) Temporary() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// IsNotFound reports whether err is an HTTP 404 from the API.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsConflict reports whether err is an HTTP 409 from the API.
func IsConflict(err error) bool { return hasStatus(err, http.StatusConflict) }

// Error codes of the load balancer API.
const (
	CodeLimitReached        = "LB_LIMIT_REACHED"
	CodeChangedByOthers     = "LB_CHANGED_BY_OTHERS"
	CodeServerNotOwned      = "LB_SERVER_NOT_OWNED"
	CodePlanLimitExceeded   = "LB_PLAN_LIMIT_EXCEEDED"
	CodeSettingNotAllowed   = "LB_SETTING_NOT_ALLOWED"
	CodeSuspended           = "LB_SUSPENDED"
	CodeConditionsNotAccept = "LB_CONDITIONS_NOT_ACCEPTED"
	CodeNotFound            = "LB_NOT_FOUND"
)

// HasCode reports whether err is an API error with the given code.
func HasCode(err error, code string) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && apiErr.Code == code
}

// IsTemporary reports whether err may go away on its own: rate limits,
// server errors and network problems. Invalid input and rejected
// credentials are not temporary.
func IsTemporary(err error) bool {
	if err == nil || errors.Is(err, ErrInvalidCredentials) {
		return false
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.Temporary()
	}
	// Anything else (timeouts, connection resets, DNS failures) is treated
	// as temporary, so that the controller tries again.
	return true
}

func hasStatus(err error, code int) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && apiErr.StatusCode == code
}

// apiErrorBody covers both error shapes the API uses: a single message string
// and a list of validation messages. The load balancer API adds a code.
type apiErrorBody struct {
	Message json.RawMessage `json:"message"`
	Code    string          `json:"code"`
}

// parseError pulls the error code and a readable message out of an error
// body. The message is never longer than 512 bytes, so a huge HTML error
// page cannot flood the logs.
func parseError(body []byte) (string, string) {
	var parsed apiErrorBody
	if err := json.Unmarshal(body, &parsed); err == nil && len(parsed.Message) > 0 {
		var s string
		if json.Unmarshal(parsed.Message, &s) == nil {
			return parsed.Code, truncate(s)
		}
		var list []string
		if json.Unmarshal(parsed.Message, &list) == nil {
			return parsed.Code, truncate(strings.Join(list, "; "))
		}
	}
	return "", truncate(strings.TrimSpace(string(body)))
}

func truncate(s string) string {
	const limit = 512
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
