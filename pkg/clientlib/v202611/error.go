package v202611

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type errorResponse struct {
	Error       *OperationError `json:"error,omitempty"`
	Code        string          `json:"code,omitempty"`
	Message     string          `json:"message,omitempty"`
	RequestID   json.RawMessage `json:"requestId,omitempty"`
	RequestTime json.RawMessage `json:"requestTime,omitempty"`
}

type responseRequestMetadata struct {
	requestID   string
	requestTime string
}

func ParseErrorResponse(resp *http.Response) string {
	if resp == nil {
		return ""
	}

	status := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if text := http.StatusText(resp.StatusCode); text != "" {
		status += " " + text
	} else if resp.StatusCode == 0 && resp.Status != "" {
		status = resp.Status
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return formatErrorResponse(status, "", "", responseMetadata(resp.Header, nil, nil))
	}

	var apiErr errorResponse
	if json.Unmarshal(body, &apiErr) != nil {
		apiErr = errorResponse{}
	}

	code := apiErr.Code
	message := apiErr.Message
	if apiErr.Error != nil {
		if apiErr.Error.Code != nil && *apiErr.Error.Code != "" {
			code = *apiErr.Error.Code
		}
		if apiErr.Error.Message != nil && *apiErr.Error.Message != "" {
			message = *apiErr.Error.Message
		}
	}

	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	return formatErrorResponse(status, code, message, responseMetadata(resp.Header, apiErr.RequestID, apiErr.RequestTime))
}

func responseMetadata(header http.Header, requestID, requestTime json.RawMessage) responseRequestMetadata {
	id := rawJSONValue(requestID)
	if id == "" {
		id = firstHeader(header, "X-Request-ID", "Request-ID", "X-Correlation-ID")
	}

	requestedAt := rawJSONValue(requestTime)
	if requestedAt == "" {
		requestedAt = firstHeader(header, "X-Request-Time", "Request-Time")
	}
	return responseRequestMetadata{requestID: id, requestTime: requestedAt}
}

func rawJSONValue(value json.RawMessage) string {
	if len(value) == 0 || string(value) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(value, &text) == nil {
		return text
	}
	return string(value)
}

func firstHeader(header http.Header, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func formatErrorResponse(status, code, message string, metadata responseRequestMetadata) string {
	parts := []string{status}
	if code != "" {
		parts = append(parts, "code="+code)
	}
	if message != "" {
		parts = append(parts, "message="+message)
	}
	if metadata.requestID != "" {
		parts = append(parts, "requestId="+metadata.requestID)
	}
	if metadata.requestTime != "" {
		parts = append(parts, "requestTime="+metadata.requestTime)
	}
	return strings.Join(parts, "; ")
}
