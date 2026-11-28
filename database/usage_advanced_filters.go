package database

import (
	"slices"
	"strings"

	"github.com/codex2api/internal/localusage"
)

const UsageTypeToolCall = "tool-call"
const UsageTypeImageGeneration = "image-generation"

func usageTypePredicate(kind string) string {
	switch kind {
	case "stream":
		return "COALESCE(u.stream, false)"
	case "sync":
		return "NOT COALESCE(u.stream, false)"
	case "local-report":
		return "u.inbound_endpoint = '" + localusage.Endpoint + "'"
	case "compact":
		return "COALESCE(u.compact, false)"
	case "history":
		return "COALESCE(u.has_compaction_history, false)"
	case UsageTypeImageGeneration:
		return generatedImageExists
	case UsageTypeToolCall:
		return "u.tool_call"
	default:
		return ""
	}
}

func ValidUsageType(kind string) bool { return usageTypePredicate(kind) != "" }

func (f UsageLogFilter) allowsEndpoint(endpoint string) bool {
	return (f.Endpoint == "" || f.Endpoint == endpoint) &&
		(len(f.Endpoints) == 0 || slices.Contains(f.Endpoints, endpoint))
}

func (f UsageLogFilter) onlyLocalUsage() bool {
	return f.Endpoint == localusage.Endpoint ||
		len(f.Types) == 1 && f.Types[0] == "local-report"
}

func (f UsageLogFilter) matchesUsageTypes(row UsageLog) bool {
	if f.NoMatches || (f.ExcludeToolCalls && row.ToolCall) {
		return false
	}
	if len(f.Types) == 0 {
		return true
	}
	for _, kind := range f.Types {
		switch kind {
		case "stream":
			if row.Stream {
				return true
			}
		case "sync":
			if !row.Stream {
				return true
			}
		case "local-report":
			if row.InboundEndpoint == localusage.Endpoint {
				return true
			}
		case "compact":
			if row.Compact {
				return true
			}
		case "history":
			if row.HasCompactionHistory {
				return true
			}
		case UsageTypeImageGeneration:
			if row.GeneratedImage {
				return true
			}
		case UsageTypeToolCall:
			if row.ToolCall {
				return true
			}
		}
	}
	return false
}

func usageTypeWhere(types []string) string {
	var parts []string
	for _, kind := range types {
		if predicate := usageTypePredicate(kind); predicate != "" {
			parts = append(parts, predicate)
		}
	}
	if len(parts) == 0 {
		return "1 = 0"
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}
