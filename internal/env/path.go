package env

import (
	"errors"
	"fmt"
	"path"
	"runtime"
	"strings"
)

// LocalPathStyle returns the path style of the Core host OS.
func LocalPathStyle() PathStyle {
	if runtime.GOOS == "windows" {
		return PathStyleWindows
	}
	return PathStylePOSIX
}

// CleanPath lexically cleans p according to style without accessing the local filesystem.
func CleanPath(style PathStyle, p string) string {
	if style == PathStyleWindows {
		return cleanWindowsPath(p)
	}
	return path.Clean(p)
}

// IsAbsPath reports whether p is an absolute path under style.
func IsAbsPath(style PathStyle, p string) bool {
	if style == PathStyleWindows {
		return isAbsWindowsPath(p)
	}
	return strings.HasPrefix(p, "/")
}

// JoinPath joins base and elem lexically according to style.
func JoinPath(style PathStyle, base, elem string) string {
	if style == PathStyleWindows {
		return joinWindowsPath(base, elem)
	}
	if base == "" && elem == "" {
		return ""
	}
	return path.Join(base, elem)
}

// DirPath returns the lexical parent directory of p under style.
func DirPath(style PathStyle, p string) string {
	if style == PathStyleWindows {
		return dirWindowsPath(p)
	}
	cleaned := path.Clean(p)
	return path.Dir(cleaned)
}

// BasePath returns the last path element of p under style.
func BasePath(style PathStyle, p string) string {
	if style == PathStyleWindows {
		return baseWindowsPath(p)
	}
	cleaned := path.Clean(p)
	return path.Base(cleaned)
}

// RelPath returns a lexical path relative to base that resolves to target.
func RelPath(style PathStyle, base, target string) (string, error) {
	if style == PathStyleWindows {
		return relWindowsPath(base, target)
	}
	return relPOSIXPath(base, target)
}

// PathWithin reports whether target is equal to root or lexically inside root.
func PathWithin(style PathStyle, root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rel, err := RelPath(style, root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	sep := "/"
	if style == PathStyleWindows {
		sep = `\`
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+sep)
}

// PathKey returns a canonical comparison key for p under style.
func PathKey(style PathStyle, p string) string {
	cleaned := CleanPath(style, p)
	if style == PathStyleWindows {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// EncodePathBucket encodes an environment ID and working directory into a
// filesystem-safe session directory bucket name.
// For LocalID, this matches internal/session/manager.go's defaultSessionDirPath
// encoding exactly: "--<replacer(trimmed)>--".
// For non-local environments, it returns "--env-<sanitizedEnvID>--<replacer(trimmed)>--".
func EncodePathBucket(envID string, style PathStyle, cwd string) string {
	normalized := NormalizeID(envID)
	trimmed := cwd
	if trimmed != "" {
		trimmed = CleanPath(style, trimmed)
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		trimmed = trimmed[1:]
	}
	replacer := strings.NewReplacer("/", "-", `\`, "-", ":", "-")
	encodedPath := replacer.Replace(trimmed)
	if normalized == LocalID {
		return "--" + encodedPath + "--"
	}
	return "--env-" + sanitizeBucketSegment(normalized) + "--" + encodedPath + "--"
}

func sanitizeBucketSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '.' || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isWinSep(b byte) bool {
	return b == '\\' || b == '/'
}

// winVolumeNameLen returns the byte length of the leading Windows volume
// (drive letter "C:" or UNC "\\host\share").
func winVolumeNameLen(p string) int {
	if len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':' {
		return 2
	}
	if len(p) >= 5 && isWinSep(p[0]) && isWinSep(p[1]) && !isWinSep(p[2]) {
		// UNC: \\host\share
		i := 2
		for i < len(p) && !isWinSep(p[i]) {
			i++
		}
		if i >= len(p) {
			return 0
		}
		// Skip single separator between host and share.
		i++
		shareStart := i
		for i < len(p) && !isWinSep(p[i]) {
			i++
		}
		if i == shareStart {
			return 0
		}
		return i
	}
	return 0
}

func isAbsWindowsPath(p string) bool {
	volLen := winVolumeNameLen(p)
	if volLen == 0 {
		return false
	}
	if volLen > 2 {
		// UNC path \\host\share is always absolute.
		return true
	}
	// Drive letter C: requires a following separator.
	return len(p) > 2 && isWinSep(p[2])
}

func cleanWindowsPath(p string) string {
	if p == "" {
		return "."
	}
	volLen := winVolumeNameLen(p)
	vol := strings.ReplaceAll(p[:volLen], "/", `\`)
	rest := strings.ReplaceAll(p[volLen:], "/", `\`)

	isUNC := volLen > 2
	rooted := len(rest) > 0 && rest[0] == '\\'

	rawParts := strings.Split(rest, `\`)
	stack := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) > 0 && stack[len(stack)-1] != ".." {
				stack = stack[:len(stack)-1]
			} else if !rooted && !isUNC {
				stack = append(stack, "..")
			}
		default:
			stack = append(stack, part)
		}
	}

	if isUNC {
		if len(stack) == 0 {
			return vol
		}
		return vol + `\` + strings.Join(stack, `\`)
	}
	if rooted {
		return vol + `\` + strings.Join(stack, `\`)
	}
	if len(stack) == 0 {
		if vol != "" {
			return vol + "."
		}
		return "."
	}
	return vol + strings.Join(stack, `\`)
}

func joinWindowsPath(base, elem string) string {
	if base == "" && elem == "" {
		return ""
	}
	if base == "" {
		return cleanWindowsPath(elem)
	}
	if elem == "" {
		return cleanWindowsPath(base)
	}
	// Match filepath.Join behavior on Windows:
	// "C:" + "a" -> "C:a", "C:\" + "a" -> "C:\a", "\\srv\sh" + "a" -> "\\srv\sh\a"
	if len(base) == 2 && isASCIIAlpha(base[0]) && base[1] == ':' {
		return cleanWindowsPath(base + elem)
	}
	if strings.HasSuffix(base, `\`) || strings.HasSuffix(base, "/") {
		return cleanWindowsPath(base + elem)
	}
	return cleanWindowsPath(base + `\` + elem)
}

func dirWindowsPath(p string) string {
	cleaned := cleanWindowsPath(p)
	volLen := winVolumeNameLen(cleaned)
	vol := cleaned[:volLen]
	rest := cleaned[volLen:]

	if rest == "" || rest == `\` {
		if vol != "" {
			if volLen == 2 && rest == `\` {
				return vol + `\`
			}
			return vol
		}
		if rest == `\` {
			return `\`
		}
		return "."
	}
	idx := strings.LastIndexByte(rest, '\\')
	if idx < 0 {
		if vol != "" {
			return vol + "."
		}
		return "."
	}
	if idx == 0 {
		if volLen > 2 {
			return vol
		}
		return vol + `\`
	}
	return vol + rest[:idx]
}

func baseWindowsPath(p string) string {
	if p == "" {
		return "."
	}
	cleaned := cleanWindowsPath(p)
	volLen := winVolumeNameLen(cleaned)
	rest := cleaned[volLen:]
	if rest == "" || rest == `\` {
		return `\`
	}
	idx := strings.LastIndexByte(rest, '\\')
	if idx < 0 {
		return rest
	}
	return rest[idx+1:]
}

func relPOSIXPath(base, target string) (string, error) {
	cb := path.Clean(base)
	ct := path.Clean(target)
	if cb == ct {
		return ".", nil
	}
	bAbs := strings.HasPrefix(cb, "/")
	tAbs := strings.HasPrefix(ct, "/")
	if bAbs != tAbs {
		return "", fmt.Errorf("rel: cannot make %q relative to %q", target, base)
	}
	bParts := splitCleanParts(strings.TrimPrefix(cb, "/"), "/")
	tParts := splitCleanParts(strings.TrimPrefix(ct, "/"), "/")
	return buildRelParts(bParts, tParts, "/", false)
}

func relWindowsPath(base, target string) (string, error) {
	cb := cleanWindowsPath(base)
	ct := cleanWindowsPath(target)
	if strings.EqualFold(cb, ct) {
		return ".", nil
	}
	bVolLen := winVolumeNameLen(cb)
	tVolLen := winVolumeNameLen(ct)
	bVol := cb[:bVolLen]
	tVol := ct[:tVolLen]
	if !strings.EqualFold(bVol, tVol) {
		return "", fmt.Errorf("rel: cannot make %q relative to %q (different volumes)", target, base)
	}
	bRest := cb[bVolLen:]
	tRest := ct[tVolLen:]
	bRooted := bVolLen > 2 || strings.HasPrefix(bRest, `\`)
	tRooted := tVolLen > 2 || strings.HasPrefix(tRest, `\`)
	if bRooted != tRooted {
		return "", fmt.Errorf("rel: cannot make %q relative to %q", target, base)
	}
	bParts := splitCleanParts(strings.TrimPrefix(bRest, `\`), `\`)
	tParts := splitCleanParts(strings.TrimPrefix(tRest, `\`), `\`)
	return buildRelParts(bParts, tParts, `\`, true)
}

func splitCleanParts(s, sep string) []string {
	if s == "" || s == "." {
		return nil
	}
	return strings.Split(s, sep)
}

func buildRelParts(bParts, tParts []string, sep string, foldCase bool) (string, error) {
	common := 0
	for common < len(bParts) && common < len(tParts) {
		eq := bParts[common] == tParts[common]
		if foldCase {
			eq = strings.EqualFold(bParts[common], tParts[common])
		}
		if !eq {
			break
		}
		common++
	}
	bRem := bParts[common:]
	tRem := tParts[common:]
	if len(bRem) > 0 && bRem[0] == ".." {
		return "", errors.New("rel: cannot make relative path through parent traversal")
	}
	if len(bRem) == 0 && len(tRem) == 0 {
		return ".", nil
	}
	out := make([]string, 0, len(bRem)+len(tRem))
	for range bRem {
		out = append(out, "..")
	}
	out = append(out, tRem...)
	return strings.Join(out, sep), nil
}
