package llm

import (
	"errors"
	"fmt"
	"strings"
)

// APIError 是服务商返回的错误。
type APIError struct {
	Status  int
	Code    string
	Message string
	Body    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("llm api error: status=%d code=%s message=%s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("llm api error: status=%d message=%s", e.Status, e.Message)
}

// IsTransient 判断错误是否值得重试（限流、服务端故障、网络抖动）。
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.Status == 408 || apiErr.Status == 409 || apiErr.Status == 429 {
			return true
		}
		if apiErr.Status >= 500 {
			return true
		}
		return false
	}
	// 网络类错误：超时、连接被拒、EOF 等，统一按可重试处理。
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout"),
		strings.Contains(msg, "deadline exceeded"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "unexpected eof"),
		strings.Contains(msg, "temporarily unavailable"),
		strings.Contains(msg, "no such host"):
		return true
	}
	return false
}

// IsContextOverflow 判断错误是否由上下文超长引起。
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		msg := strings.ToLower(apiErr.Message + " " + apiErr.Body)
		return strings.Contains(msg, "context length") ||
			strings.Contains(msg, "maximum context") ||
			strings.Contains(msg, "too many tokens") ||
			strings.Contains(msg, "context_length_exceeded") ||
			strings.Contains(msg, "range of input length")
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "context length") || strings.Contains(msg, "too many tokens")
}

// IsAuthError 判断是否为密钥/权限问题（重试无意义）。
func IsAuthError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == 401 || apiErr.Status == 403
	}
	return false
}
