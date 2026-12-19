package env

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ResolvedSSHConfig holds resolved parameters for a host alias from ~/.ssh/config.
type ResolvedSSHConfig struct {
	HostName      string
	Port          int
	User          string
	IdentityFiles []string
}

// ResolveSSHConfigFile parses configPath (e.g. ~/.ssh/config) for alias.
// Missing or unreadable config files return a zero ResolvedSSHConfig.
func ResolveSSHConfigFile(configPath, alias, homeDir string) ResolvedSSHConfig {
	if configPath == "" || alias == "" {
		return ResolvedSSHConfig{}
	}
	f, err := os.Open(configPath)
	if err != nil {
		return ResolvedSSHConfig{}
	}
	defer f.Close()
	return ParseSSHConfig(f, alias, homeDir)
}

// ParseSSHConfig parses an OpenSSH config stream for alias following
// OpenSSH first-match-wins semantics for HostName, User, and Port,
// while accumulating matching IdentityFile entries in order.
func ParseSSHConfig(r io.Reader, alias, homeDir string) ResolvedSSHConfig {
	var res ResolvedSSHConfig
	if r == nil || alias == "" {
		return res
	}
	seenID := make(map[string]struct{})
	// Options before any Host block apply globally in OpenSSH.
	matched := true

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := stripSSHConfigComment(scanner.Text())
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, rest := splitSSHConfigKeyValue(line)
		if key == "" {
			continue
		}
		lowerKey := strings.ToLower(key)
		switch lowerKey {
		case "host":
			patterns := splitSSHConfigTokens(rest)
			matched = matchSSHHostPatterns(alias, patterns)
		case "match":
			// Match directives are not evaluated; stop matching until next Host block.
			matched = false
		default:
			if !matched {
				continue
			}
			val := unquoteSSHConfigValue(rest)
			switch lowerKey {
			case "hostname":
				if res.HostName == "" && val != "" {
					res.HostName = strings.ReplaceAll(val, "%h", alias)
				}
			case "user":
				if res.User == "" && val != "" {
					res.User = val
				}
			case "port":
				if res.Port == 0 && val != "" {
					if p, err := strconv.Atoi(val); err == nil && p > 0 && p <= 65535 {
						res.Port = p
					}
				}
			case "identityfile":
				if val != "" {
					expanded := expandLocalTilde(val, homeDir)
					if _, exists := seenID[expanded]; !exists {
						seenID[expanded] = struct{}{}
						res.IdentityFiles = append(res.IdentityFiles, expanded)
					}
				}
			}
		}
	}
	return res
}

func stripSSHConfigComment(line string) string {
	inQuotes := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuotes = !inQuotes
		case '#':
			if !inQuotes {
				return line[:i]
			}
		}
	}
	return line
}

func splitSSHConfigKeyValue(line string) (string, string) {
	i := 0
	for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != '=' {
		i++
	}
	key := line[:i]
	rest := line[i:]
	rest = strings.TrimLeft(rest, " \t")
	if strings.HasPrefix(rest, "=") {
		rest = strings.TrimLeft(rest[1:], " \t")
	}
	return key, strings.TrimSpace(rest)
}

func unquoteSSHConfigValue(val string) string {
	val = strings.TrimSpace(val)
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		return val[1 : len(val)-1]
	}
	return val
}

func splitSSHConfigTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	inQuotes := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"':
			inQuotes = !inQuotes
		case (ch == ' ' || ch == '\t') && !inQuotes:
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func matchSSHHostPatterns(host string, patterns []string) bool {
	matched := false
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "!") {
			if matchSSHWildcard(pat[1:], host) {
				return false
			}
			continue
		}
		if matchSSHWildcard(pat, host) {
			matched = true
		}
	}
	return matched
}

// matchSSHWildcard matches OpenSSH glob patterns supporting '*' and '?'.
func matchSSHWildcard(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func expandLocalTilde(p, homeDir string) string {
	if p == "" || homeDir == "" {
		return p
	}
	if p == "~" {
		return homeDir
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(homeDir, p[2:])
	}
	return p
}
