// Package failure classifies JSON-RPC errors observed from an agy worker.
// Only high-confidence quota signals trigger automatic session migration.
package failure

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
)

func errorsAs(err error, target any) bool { return errors.As(err, target) }

type Kind string

const (
	Generic   Kind = "generic"
	Quota     Kind = "quota"
	Auth      Kind = "auth"
	Cancelled Kind = "cancelled"
)

var quotaPhrases = []string{
	"resource_exhausted",
	"resource exhausted",
	"rate limit",
	"rate-limit",
	"ratelimit",
	"too many requests",
	"quota",
	"usage limit",
	"limit reached",
	"out of credits",
	"insufficient credits",
	"quota exceeded",
	"account exhausted",
	"billing hard limit",
}

var authPhrases = []string{
	"unauthorized",
	"unauthenticated",
	"not signed in",
	"not logged in",
	"login required",
	"authentication failed",
	"invalid_grant",
	"invalid token",
	"expired token",
	"token expired",
	"license",
	"not eligible",
	"eligibility",
	"subscription required",
	"reauthentication",
	"re-authentication",
}

// HasWord reports whether text contains needle as a standalone numeric token
// (so "429" matches `status": 429` but not a longer number).
func HasWord(text, needle string) bool {
	for i := 0; ; {
		idx := strings.Index(text[i:], needle)
		if idx < 0 {
			return false
		}
		start := i + idx
		end := start + len(needle)
		beforeOK := start == 0 || !isDigit(text[start-1])
		afterOK := end == len(text) || !isDigit(text[end])
		if beforeOK && afterOK {
			return true
		}
		i = start + 1
	}
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// ClassifyRPC classifies an upstream JSON-RPC error object. It never uses
// assistant-generated text, only the error message/data/code.
func ClassifyRPC(err *acp.RPCError) Kind {
	if err == nil {
		return Generic
	}
	msg := strings.ToLower(err.Message)
	data := strings.ToLower(string(err.Data))
	if len(data) > 8192 {
		data = data[:8192]
	}
	combined := msg + "\n" + data
	if err.Code == 429 || err.Code == -429 {
		return Quota
	}
	// Structured checks first.
	var obj map[string]any
	if len(err.Data) > 0 && json.Unmarshal(err.Data, &obj) == nil {
		if k := classifyMap(obj, 0); k != Generic {
			return k
		}
	}
	if HasWord(combined, "429") {
		return Quota
	}
	for _, p := range quotaPhrases {
		if strings.Contains(combined, p) {
			return Quota
		}
	}
	if err.Code == 401 || err.Code == 403 {
		return Auth
	}
	if HasWord(combined, "401") || HasWord(combined, "403") {
		return Auth
	}
	for _, p := range authPhrases {
		if strings.Contains(msg, p) || strings.Contains(data, p) {
			return Auth
		}
	}
	return Generic
}

func classifyMap(obj map[string]any, depth int) Kind {
	if depth > 4 {
		return Generic
	}
	for k, v := range obj {
		key := strings.ToLower(k)
		switch key {
		case "status", "httpstatus", "http_status", "statuscode", "status_code":
			switch n := v.(type) {
			case float64:
				if n == 429 {
					return Quota
				}
				if n == 401 || n == 403 {
					return Auth
				}
			case string:
				if n == "429" || strings.EqualFold(n, "RESOURCE_EXHAUSTED") || strings.EqualFold(n, "TOO_MANY_REQUESTS") {
					return Quota
				}
				if n == "401" || n == "403" || strings.EqualFold(n, "UNAUTHENTICATED") || strings.EqualFold(n, "PERMISSION_DENIED") {
					return Auth
				}
			}
		case "reason", "type", "code", "error":
			if s, ok := v.(string); ok {
				low := strings.ToLower(s)
				if strings.Contains(low, "resource_exhausted") || strings.Contains(low, "quota") || strings.Contains(low, "rate_limit") || strings.Contains(low, "ratelimit") {
					return Quota
				}
				if strings.Contains(low, "unauthenticated") || strings.Contains(low, "unauthorized") || strings.Contains(low, "permission_denied") {
					return Auth
				}
			}
		}
		if m, ok := v.(map[string]any); ok {
			if k := classifyMap(m, depth+1); k != Generic {
				return k
			}
		}
	}
	return Generic
}

// ClassifyRawError parses and classifies a raw JSON-RPC error object.
func ClassifyRawError(raw json.RawMessage) Kind {
	return ClassifyRPC(acp.ParseRPCError(raw))
}

// RawCarrier is implemented by upstream errors that retain their JSON-RPC
// error object, allowing classification without importing the daemon package.
type RawCarrier interface {
	RawRPCError() json.RawMessage
}

// ClassifyError classifies an error chain when it carries a JSON-RPC error.
// All other errors are Generic.
func ClassifyError(err error) Kind {
	if err == nil {
		return Generic
	}
	var carrier RawCarrier
	if errorsAs(err, &carrier) && len(carrier.RawRPCError()) > 0 {
		return ClassifyRawError(carrier.RawRPCError())
	}
	return Generic
}
