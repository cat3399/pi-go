package tool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/cat3399/pi-go/internal/env"
	"golang.org/x/text/unicode/norm"
)

const narrowNoBreakSpace = "\u202f"

var screenshotAMPM = regexp.MustCompile(` (?i:(am|pm))\.`)

func normalizeSuppliedToolPath(supplied string) (string, error) {
	if !utf8.ValidString(supplied) {
		return "", fmt.Errorf("%w: path must be valid UTF-8", ErrFilesystemPath)
	}
	if strings.IndexByte(supplied, 0) >= 0 {
		return "", fmt.Errorf("%w: path contains NUL", ErrFilesystemPath)
	}
	if strings.HasPrefix(supplied, "@") {
		supplied = strings.TrimPrefix(supplied, "@")
	}
	supplied = normalizeUnicodeSpaces(supplied)
	if supplied == "" {
		supplied = "."
	}
	return supplied, nil
}

// resolveToolPath has one shared policy for every local filesystem operation.
// The Pi-compatible @ prefix and Unicode-space normalization are input
// ergonomics, not a security mechanism. No symlink/root confinement is implied.
func resolveToolPath(cwd, supplied string) (string, error) {
	normalized, err := normalizeSuppliedToolPath(supplied)
	if err != nil {
		return "", err
	}
	if normalized == "~" || strings.HasPrefix(normalized, "~/") || strings.HasPrefix(normalized, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("%w: resolve home directory: %w", ErrFilesystemPath, err)
		}
		if normalized == "~" {
			normalized = home
		} else {
			normalized = filepath.Join(home, normalized[2:])
		}
	}
	if !filepath.IsAbs(normalized) {
		normalized = filepath.Join(cwd, normalized)
	}
	return filepath.Clean(normalized), nil
}

func resolveToolPathForDriver(ctx context.Context, driver env.Driver, workingDir, supplied string) (string, error) {
	if !isRemoteEnv(driver) {
		return resolveToolPath(workingDir, supplied)
	}
	normalized, err := normalizeSuppliedToolPath(supplied)
	if err != nil {
		return "", err
	}
	resolved, err := env.ResolveEnvPath(ctx, driver, workingDir, normalized)
	if err != nil {
		if failure := contextFailure(ctx); failure != nil {
			return "", failure
		}
		return "", fmt.Errorf("%w: %w", ErrFilesystemPath, err)
	}
	return resolved, nil
}

func normalizeUnicodeSpaces(value string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u00a0', '\u2002', '\u2003', '\u2004', '\u2005', '\u2006', '\u2007', '\u2008', '\u2009', '\u200a', '\u202f', '\u205f', '\u3000':
			return ' '
		default:
			return r
		}
	}, value)
}

// resolveReadPathForDriver retains the four documented macOS screenshot
// fallbacks across both local and remote drivers. It only chooses a variant
// that exists; write/edit never rewrite an accidental lookalike path.
func resolveReadPathForDriver(ctx context.Context, driver env.Driver, workingDir, supplied string) (string, error) {
	resolved, err := resolveToolPathForDriver(ctx, driver, workingDir, supplied)
	if err != nil {
		return "", err
	}
	fio, err := driverFileIO(driver)
	if err != nil {
		return "", err
	}
	if _, statErr := fio.Lstat(ctx, resolved); statErr == nil {
		return resolved, nil
	} else if failure := contextFailure(ctx); failure != nil {
		return "", failure
	}
	variants := []string{
		screenshotAMPM.ReplaceAllString(resolved, narrowNoBreakSpace+"${1}."),
		resolvedNFD(resolved),
		strings.ReplaceAll(resolved, "'", "’"),
	}
	variants = append(variants, strings.ReplaceAll(resolvedNFD(resolved), "'", "’"))
	for _, candidate := range variants {
		if candidate == resolved {
			continue
		}
		if _, statErr := fio.Lstat(ctx, candidate); statErr == nil {
			return candidate, nil
		} else if failure := contextFailure(ctx); failure != nil {
			return "", failure
		}
	}
	return resolved, nil
}

func resolvedNFD(value string) string { return norm.NFD.String(value) }

func driverFileIO(driver env.Driver) (env.FileIO, error) {
	if driver == nil || driver.FileIO() == nil {
		return nil, fmt.Errorf("%w: file IO is unavailable", env.ErrUnsupported)
	}
	return driver.FileIO(), nil
}

func isNotExistError(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) || errors.Is(err, env.ErrNotFound)
}

func formatMutationKey(envID, canonicalPath string) string {
	return env.NormalizeID(envID) + "\x00" + canonicalPath
}

func resolveMutationKeyForDriver(ctx context.Context, driver env.Driver, target string) (string, string, error) {
	canonical, err := resolveMutationDestinationForDriver(ctx, driver, target)
	if err != nil {
		return "", "", err
	}
	style := env.LocalPathStyle()
	envID := env.LocalID
	if driver != nil {
		style = driver.PathStyle()
		envID = env.NormalizeID(driver.ID())
	}
	pathKey := env.PathKey(style, canonical)
	return formatMutationKey(envID, pathKey), canonical, nil
}

func resolveMutationDestinationForDriver(ctx context.Context, driver env.Driver, requested string) (string, error) {
	fio, err := driverFileIO(driver)
	if err != nil {
		return "", err
	}
	style := driver.PathStyle()
	current := env.CleanPath(style, requested)
	for depth := 0; depth < 255; depth++ {
		if err := contextFailure(ctx); err != nil {
			return "", err
		}
		info, err := fio.Lstat(ctx, current)
		if isNotExistError(err) {
			return resolveMissingDestinationForDriver(ctx, driver, current)
		}
		if err != nil {
			return "", fmt.Errorf("inspect destination: %w", err)
		}
		if !info.IsSymlink {
			if resolved, rpErr := fio.Realpath(ctx, current); rpErr == nil && resolved != "" {
				return env.CleanPath(style, resolved), nil
			}
			return env.CleanPath(style, current), nil
		}
		link := info.Target
		if link == "" {
			var readErr error
			link, readErr = fio.Readlink(ctx, current)
			if readErr != nil {
				return "", fmt.Errorf("%w: read destination symlink: %w", ErrFilesystemPath, readErr)
			}
		}
		if env.IsAbsPath(style, link) {
			current = env.CleanPath(style, link)
		} else {
			current = env.JoinPath(style, env.DirPath(style, current), link)
		}
	}
	return "", fmt.Errorf("%w: too many destination symlinks", ErrFilesystemPath)
}

func resolveMissingDestinationForDriver(ctx context.Context, driver env.Driver, destination string) (string, error) {
	fio, err := driverFileIO(driver)
	if err != nil {
		return "", err
	}
	style := driver.PathStyle()
	parent := env.DirPath(style, destination)
	remainder := env.BasePath(style, destination)
	for {
		if err := contextFailure(ctx); err != nil {
			return "", err
		}
		if parent == "" || parent == "." {
			return env.CleanPath(style, destination), nil
		}
		resolved, err := fio.Realpath(ctx, parent)
		if err == nil && resolved != "" {
			return env.JoinPath(style, resolved, remainder), nil
		}
		if err != nil && !isNotExistError(err) {
			if _, statErr := fio.Stat(ctx, parent); statErr == nil {
				return env.JoinPath(style, parent, remainder), nil
			} else if !isNotExistError(statErr) {
				if failure := contextFailure(ctx); failure != nil {
					return "", failure
				}
				return "", fmt.Errorf("%w: resolve destination parent: %w", ErrFilesystemPath, err)
			}
		}
		next := env.DirPath(style, parent)
		if next == parent || next == "" || next == "." {
			return env.CleanPath(style, destination), nil
		}
		remainder = env.JoinPath(style, env.BasePath(style, parent), remainder)
		parent = next
	}
}

// mutationKey resolves existing aliases and the deepest existing parent for a
// local target. Retained for direct local alias-lock verification tests.
func mutationKey(path string) (string, error) {
	local := env.NewLocalDriver(env.Config{ID: env.LocalID, Driver: env.DriverLocal})
	key, _, err := resolveMutationKeyForDriver(context.Background(), local, filepath.Clean(path))
	return key, err
}
