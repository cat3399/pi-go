package product

import (
	"slices"
	"strings"
)

// Session variables are per invocation. Discard inherited and configured
// values before injecting the current session's metadata.
var sessionKeys = []string{
	"PI_ENVIRONMENT_ID", "PI_EXECUTABLE", "PI_MODEL", "PI_PROVIDER", "PI_REASONING_LEVEL",
	"PI_SESSION_AGENT_DIR", "PI_SESSION_ENDPOINT", "PI_SESSION_FILE", "PI_SESSION_ID", "PI_SESSION_TOKEN",
}

func SessionEnvKeys() []string { return slices.Clone(sessionKeys) }
func IsSessionEnv(key string, foldCase bool) bool {
	if foldCase {
		key = strings.ToUpper(key)
	}
	return slices.Contains(sessionKeys, key)
}

// CoreOnlyEnv identifies paths and credentials that cannot cross hosts,
// even when provided as explicit overlays.
func CoreOnlyEnv(key string, foldCase bool) bool {
	if foldCase {
		key = strings.ToUpper(key)
	}
	switch key {
	case "PI_EXECUTABLE", "PI_SESSION_FILE", "PI_SESSION_ENDPOINT", "PI_SESSION_TOKEN", "PI_SESSION_AGENT_DIR":
		return true
	}
	return false
}
