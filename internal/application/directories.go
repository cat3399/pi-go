package application

import (
	"context"
	"errors"
	"os"
	"runtime"
	"sort"
	"strings"

	"github.com/cat3399/pi-go/internal/env"
)

var (
	ErrDirectoryNotFound = errors.New("directory does not exist")
	ErrPathNotDirectory  = errors.New("path is not a directory")
)

type DirectoryEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type DirectoryBrowseResult struct {
	Path        string
	ParentPath  *string
	Directories []DirectoryEntry
	Drives      []DirectoryEntry
}

func (s *Service) BrowseDirectories(ctx context.Context, envID, requested string) (DirectoryBrowseResult, error) {
	ctx = normalizeContext(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return DirectoryBrowseResult{}, cause
	}
	normID, err := validateOptionalEnvID(envID)
	if err != nil {
		return DirectoryBrowseResult{}, err
	}
	requested = strings.TrimSpace(requested)
	if normID == env.LocalID && runtime.GOOS == "windows" && requested == "" {
		return DirectoryBrowseResult{Drives: listWindowsDrives()}, nil
	}
	driver, err := s.acquireEnvDriver(ctx, normID)
	if err != nil {
		return DirectoryBrowseResult{}, err
	}
	fio := driver.FileIO()
	if fio == nil {
		return DirectoryBrowseResult{}, env.ErrUnsupported
	}
	style := driver.PathStyle()
	if requested == "" {
		if normID == env.LocalID {
			home, homeErr := os.UserHomeDir()
			if homeErr != nil {
				return DirectoryBrowseResult{}, homeErr
			}
			requested = home
		} else {
			info := driver.SnapshotInfo()
			switch {
			case strings.TrimSpace(info.DefaultCWD) != "":
				requested = info.DefaultCWD
			case strings.TrimSpace(info.HomeDir) != "":
				requested = info.HomeDir
			default:
				if probed, pingErr := driver.Ping(ctx); pingErr == nil {
					if strings.TrimSpace(probed.DefaultCWD) != "" {
						requested = probed.DefaultCWD
					} else if strings.TrimSpace(probed.HomeDir) != "" {
						requested = probed.HomeDir
					}
				}
			}
			if requested == "" {
				if style == env.PathStyleWindows {
					requested = `C:\`
				} else {
					requested = "/"
				}
			}
		}
	}
	resolved, err := env.ResolveEnvPath(ctx, driver, "", requested)
	if err != nil {
		return DirectoryBrowseResult{}, err
	}
	real, err := fio.Realpath(ctx, resolved)
	if errors.Is(err, env.ErrUnsupported) {
		real = resolved
	} else if errors.Is(err, os.ErrNotExist) {
		return DirectoryBrowseResult{}, ErrDirectoryNotFound
	} else if err != nil {
		return DirectoryBrowseResult{}, err
	}
	real = env.CleanPath(style, real)
	statInfo, err := fio.Stat(ctx, real)
	if errors.Is(err, os.ErrNotExist) {
		return DirectoryBrowseResult{}, ErrDirectoryNotFound
	}
	if err != nil {
		return DirectoryBrowseResult{}, err
	}
	if !statInfo.IsDir {
		return DirectoryBrowseResult{}, ErrPathNotDirectory
	}
	entries, err := fio.ReadDir(ctx, real)
	if err != nil {
		return DirectoryBrowseResult{}, err
	}
	directories := make([]DirectoryEntry, 0)
	for _, entry := range entries {
		if entry.Name == "" || entry.Name == "." || entry.Name == ".." {
			continue
		}
		entryPath := env.JoinPath(style, real, entry.Name)
		isDirectory := entry.IsDir
		if entry.IsSymlink && !isDirectory {
			targetInfo, targetErr := fio.Stat(ctx, entryPath)
			if targetErr == nil && targetInfo.IsDir {
				isDirectory = true
			}
		}
		if isDirectory {
			directories = append(directories, DirectoryEntry{Name: entry.Name, Path: entryPath})
		}
	}
	sort.SliceStable(directories, func(left, right int) bool {
		return strings.ToLower(directories[left].Name) < strings.ToLower(directories[right].Name)
	})
	result := DirectoryBrowseResult{Path: real, Directories: directories}
	parent := env.DirPath(style, real)
	if parent != real {
		result.ParentPath = &parent
	}
	return result, nil
}

func listWindowsDrives() []DirectoryEntry {
	result := make([]DirectoryEntry, 0)
	for letter := 'A'; letter <= 'Z'; letter++ {
		path := string(letter) + `:\`
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			result = append(result, DirectoryEntry{Name: string(letter) + ":", Path: path})
		}
	}
	return result
}
