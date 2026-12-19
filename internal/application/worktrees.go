package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/env"
)

const gitOperationTimeout = 10 * time.Second

var invalidWorktreeDirectoryCharacters = regexp.MustCompile(`[\\/:*?"<>|\s]+`)

type WorktreeInfo struct {
	Path   string  `json:"path"`
	Branch *string `json:"branch"`
	IsMain bool    `json:"isMain"`
}

type WorktreeList struct {
	ProjectRoot string
	IsGit       bool
	IsTopLevel  bool
	Worktrees   []WorktreeInfo
}

type WorktreeCreated struct {
	Path   string
	Branch string
}

type projectInfo struct {
	root      string
	branch    *string
	worktree  bool
	topLevel  bool
	gitBacked bool
}

func (s *Service) ListWorktrees(ctx context.Context, cwd string) (WorktreeList, error) {
	return s.ListWorktreesInEnv(ctx, env.LocalID, cwd)
}

func (s *Service) ListWorktreesInEnv(ctx context.Context, envID, cwd string) (WorktreeList, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return WorktreeList{}, err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		resolved, err := s.authorizeResourcePath(cwd, true)
		if err != nil {
			return WorktreeList{}, err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return WorktreeList{}, err
		}
		if !info.IsDir() {
			return WorktreeList{}, ErrPathNotDirectory
		}
		project := resolveGitProject(ctx, resolved)
		result := WorktreeList{
			ProjectRoot: project.root, IsGit: project.gitBacked, IsTopLevel: project.topLevel,
			Worktrees: []WorktreeInfo{},
		}
		if !project.gitBacked {
			return result, nil
		}
		worktrees, err := listGitWorktrees(ctx, resolved)
		if err != nil {
			result.IsGit = false
			return result, nil
		}
		result.Worktrees = worktrees
		s.allowResourceRoot(project.root)
		for _, worktree := range worktrees {
			s.allowResourceRoot(worktree.Path)
		}
		return result, nil
	}

	driver, resolved, err := s.authorizeResourcePathInEnv(ctx, normID, cwd, true)
	if err != nil {
		return WorktreeList{}, err
	}
	style := driver.PathStyle()
	info, err := driver.FileIO().Stat(ctx, resolved)
	if err != nil {
		return WorktreeList{}, err
	}
	if !info.IsDir {
		return WorktreeList{}, ErrPathNotDirectory
	}
	project := resolveGitProjectInEnv(ctx, driver, resolved)
	result := WorktreeList{
		ProjectRoot: project.root, IsGit: project.gitBacked, IsTopLevel: project.topLevel,
		Worktrees: []WorktreeInfo{},
	}
	if !project.gitBacked {
		return result, nil
	}
	worktrees, err := listGitWorktreesInEnv(ctx, driver, resolved)
	if err != nil {
		result.IsGit = false
		return result, nil
	}
	result.Worktrees = worktrees
	s.allowResourceRootInEnv(normID, style, project.root)
	for _, worktree := range worktrees {
		s.allowResourceRootInEnv(normID, style, worktree.Path)
	}
	return result, nil
}

func (s *Service) AddWorktree(ctx context.Context, cwd, branch string) (WorktreeCreated, error) {
	return s.AddWorktreeInEnv(ctx, env.LocalID, cwd, branch)
}

func (s *Service) AddWorktreeInEnv(ctx context.Context, envID, cwd, branch string) (WorktreeCreated, error) {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return WorktreeCreated{}, err
		}
	}
	normID := env.NormalizeID(envID)
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return WorktreeCreated{}, errors.New("branch is required")
	}
	directoryName := strings.Trim(invalidWorktreeDirectoryCharacters.ReplaceAllString(branch, "-"), "-")
	if directoryName == "" {
		return WorktreeCreated{}, fmt.Errorf("invalid branch name: %s", branch)
	}
	if normID == env.LocalID {
		resolved, err := s.authorizeResourcePath(cwd, true)
		if err != nil {
			return WorktreeCreated{}, err
		}
		commonDirectory, err := runGit(ctx, resolved, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return WorktreeCreated{}, err
		}
		repositoryRoot := filepath.Dir(strings.TrimSpace(commonDirectory))
		baseDirectory := repositoryRoot + "-worktrees"
		worktreePath := filepath.Join(baseDirectory, directoryName)
		if _, err := os.Stat(worktreePath); err == nil {
			return WorktreeCreated{}, fmt.Errorf("directory already exists: %s", worktreePath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return WorktreeCreated{}, err
		}
		if err := os.MkdirAll(baseDirectory, 0o700); err != nil {
			return WorktreeCreated{}, err
		}
		_, branchErr := runGit(ctx, repositoryRoot, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		arguments := []string{"worktree", "add"}
		if branchErr != nil {
			arguments = append(arguments, "-b", branch)
		}
		arguments = append(arguments, "--", worktreePath)
		if branchErr == nil {
			arguments = append(arguments, branch)
		}
		if _, err := runGit(ctx, repositoryRoot, arguments...); err != nil {
			return WorktreeCreated{}, err
		}
		s.allowResourceRoot(worktreePath)
		return WorktreeCreated{Path: worktreePath, Branch: branch}, nil
	}

	driver, resolved, err := s.authorizeResourcePathInEnv(ctx, normID, cwd, true)
	if err != nil {
		return WorktreeCreated{}, err
	}
	fio := driver.FileIO()
	style := driver.PathStyle()
	commonDirectory, err := runGitInEnv(ctx, driver, resolved, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return WorktreeCreated{}, err
	}
	repositoryRoot := env.DirPath(style, strings.TrimSpace(commonDirectory))
	baseDirectory := repositoryRoot + "-worktrees"
	worktreePath := env.JoinPath(style, baseDirectory, directoryName)
	if _, statErr := fio.Stat(ctx, worktreePath); statErr == nil {
		return WorktreeCreated{}, fmt.Errorf("directory already exists: %s", worktreePath)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return WorktreeCreated{}, statErr
	}
	if err := fio.MkdirAll(ctx, baseDirectory, 0o700); err != nil {
		return WorktreeCreated{}, err
	}
	_, branchErr := runGitInEnv(ctx, driver, repositoryRoot, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	arguments := []string{"worktree", "add"}
	if branchErr != nil {
		arguments = append(arguments, "-b", branch)
	}
	arguments = append(arguments, "--", worktreePath)
	if branchErr == nil {
		arguments = append(arguments, branch)
	}
	if _, err := runGitInEnv(ctx, driver, repositoryRoot, arguments...); err != nil {
		return WorktreeCreated{}, err
	}
	s.allowResourceRootInEnv(normID, style, worktreePath)
	return WorktreeCreated{Path: worktreePath, Branch: branch}, nil
}

func (s *Service) RemoveWorktree(ctx context.Context, cwd, target string, force bool) error {
	return s.RemoveWorktreeInEnv(ctx, env.LocalID, cwd, target, force)
}

func (s *Service) RemoveWorktreeInEnv(ctx context.Context, envID, cwd, target string, force bool) error {
	ctx = normalizeContext(ctx)
	if strings.TrimSpace(envID) != "" {
		if err := env.ValidateID(strings.TrimSpace(envID)); err != nil {
			return err
		}
	}
	normID := env.NormalizeID(envID)
	if normID == env.LocalID {
		resolved, err := s.authorizeResourcePath(cwd, true)
		if err != nil {
			return err
		}
		worktrees, err := listGitWorktrees(ctx, resolved)
		if err != nil {
			return err
		}
		target = filepath.Clean(strings.TrimSpace(target))
		var selected *WorktreeInfo
		for index := range worktrees {
			if filepath.Clean(worktrees[index].Path) == target {
				selected = &worktrees[index]
				break
			}
		}
		if selected == nil {
			return fmt.Errorf("not a worktree of this repository: %s", target)
		}
		if selected.IsMain {
			return errors.New("cannot remove the main worktree")
		}
		arguments := []string{"worktree", "remove"}
		if force {
			arguments = append(arguments, "--force")
		}
		arguments = append(arguments, target)
		_, err = runGit(ctx, resolved, arguments...)
		return err
	}

	driver, resolved, err := s.authorizeResourcePathInEnv(ctx, normID, cwd, true)
	if err != nil {
		return err
	}
	style := driver.PathStyle()
	worktrees, err := listGitWorktreesInEnv(ctx, driver, resolved)
	if err != nil {
		return err
	}
	cleanedTarget := env.CleanPath(style, strings.TrimSpace(target))
	targetKey := env.PathKey(style, cleanedTarget)
	var selected *WorktreeInfo
	for index := range worktrees {
		if env.PathKey(style, worktrees[index].Path) == targetKey {
			selected = &worktrees[index]
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("not a worktree of this repository: %s", cleanedTarget)
	}
	if selected.IsMain {
		return errors.New("cannot remove the main worktree")
	}
	arguments := []string{"worktree", "remove"}
	if force {
		arguments = append(arguments, "--force")
	}
	arguments = append(arguments, selected.Path)
	_, err = runGitInEnv(ctx, driver, resolved, arguments...)
	return err
}

func resolveGitProjectInEnv(ctx context.Context, driver env.Driver, cwd string) projectInfo {
	fallback := projectInfo{root: cwd}
	output, err := runGitInEnv(ctx, driver, cwd,
		"rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir", "--show-toplevel", "--abbrev-ref", "HEAD",
	)
	if err != nil {
		return fallback
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 4 {
		return fallback
	}
	style := driver.PathStyle()
	commonDirectory := env.CleanPath(style, strings.TrimSpace(lines[0]))
	gitDirectory := env.CleanPath(style, strings.TrimSpace(lines[1]))
	topLevel := env.CleanPath(style, strings.TrimSpace(lines[2]))
	branchName := strings.TrimSpace(lines[3])
	realCWD := env.CleanPath(style, cwd)
	if value, rpErr := driver.FileIO().Realpath(ctx, cwd); rpErr == nil && value != "" {
		realCWD = env.CleanPath(style, value)
	}
	isTopLevel := env.PathKey(style, topLevel) == env.PathKey(style, realCWD)
	isWorktree := env.PathKey(style, gitDirectory) != env.PathKey(style, commonDirectory) && isTopLevel
	root := cwd
	if isWorktree {
		root = env.DirPath(style, commonDirectory)
	}
	var branch *string
	if branchName != "" && branchName != "HEAD" {
		branch = &branchName
	}
	return projectInfo{root: root, branch: branch, worktree: isWorktree, topLevel: isTopLevel, gitBacked: true}
}

func listGitWorktreesInEnv(ctx context.Context, driver env.Driver, cwd string) ([]WorktreeInfo, error) {
	output, err := runGitInEnv(ctx, driver, cwd, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	style := driver.PathStyle()
	fio := driver.FileIO()
	result := make([]WorktreeInfo, 0)
	type pendingWorktree struct {
		path     string
		branch   *string
		prunable bool
	}
	current := pendingWorktree{}
	flush := func() {
		if current.path != "" && !current.prunable {
			cleaned := env.CleanPath(style, current.path)
			if info, statErr := fio.Stat(ctx, cleaned); statErr == nil && info.IsDir {
				result = append(result, WorktreeInfo{Path: cleaned, Branch: current.branch, IsMain: len(result) == 0})
			}
		}
		current = pendingWorktree{}
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			current.path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		case strings.HasPrefix(line, "branch ") && current.path != "":
			branch := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "branch ")), "refs/heads/")
			current.branch = &branch
		case strings.HasPrefix(line, "prunable"):
			current.prunable = true
		case strings.TrimSpace(line) == "":
			flush()
		}
	}
	flush()
	return result, nil
}

func runGitInEnv(ctx context.Context, driver env.Driver, cwd string, arguments ...string) (string, error) {
	output, err := runGitRawInEnv(ctx, driver, cwd, gitStatusMaxBytes, arguments...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func resolveGitProject(ctx context.Context, cwd string) projectInfo {
	fallback := projectInfo{root: cwd}
	output, err := runGit(ctx, cwd,
		"rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir", "--show-toplevel", "--abbrev-ref", "HEAD",
	)
	if err != nil {
		return fallback
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 4 {
		return fallback
	}
	commonDirectory := strings.TrimSpace(lines[0])
	gitDirectory := strings.TrimSpace(lines[1])
	topLevel := strings.TrimSpace(lines[2])
	branchName := strings.TrimSpace(lines[3])
	realCWD := cwd
	if value, err := filepath.EvalSymlinks(cwd); err == nil {
		realCWD = value
	}
	isTopLevel := filepath.Clean(topLevel) == filepath.Clean(realCWD)
	isWorktree := gitDirectory != commonDirectory && isTopLevel
	root := cwd
	if isWorktree {
		root = filepath.Dir(commonDirectory)
	}
	var branch *string
	if branchName != "" && branchName != "HEAD" {
		branch = &branchName
	}
	return projectInfo{root: root, branch: branch, worktree: isWorktree, topLevel: isTopLevel, gitBacked: true}
}

func listGitWorktrees(ctx context.Context, cwd string) ([]WorktreeInfo, error) {
	output, err := runGit(ctx, cwd, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	result := make([]WorktreeInfo, 0)
	type pendingWorktree struct {
		path     string
		branch   *string
		prunable bool
	}
	current := pendingWorktree{}
	flush := func() {
		if current.path != "" && !current.prunable {
			if info, statErr := os.Stat(current.path); statErr == nil && info.IsDir() {
				result = append(result, WorktreeInfo{Path: current.path, Branch: current.branch, IsMain: len(result) == 0})
			}
		}
		current = pendingWorktree{}
	}
	for _, line := range strings.Split(output, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			current.path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		case strings.HasPrefix(line, "branch ") && current.path != "":
			branch := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "branch ")), "refs/heads/")
			current.branch = &branch
		case strings.HasPrefix(line, "prunable"):
			current.prunable = true
		case strings.TrimSpace(line) == "":
			flush()
		}
	}
	flush()
	return result, nil
}

func runGit(ctx context.Context, cwd string, arguments ...string) (string, error) {
	operationContext, cancel := context.WithTimeout(normalizeContext(ctx), gitOperationTimeout)
	defer cancel()
	command := exec.CommandContext(operationContext, "git", append([]string{"-C", cwd}, arguments...)...)
	command.Env = append(os.Environ(), "LC_ALL=C")
	output, err := command.Output()
	if err == nil {
		return strings.TrimSpace(string(output)), nil
	}
	if errors.Is(operationContext.Err(), context.DeadlineExceeded) {
		return "", errors.New("git operation timed out")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		message := strings.TrimSpace(string(exit.Stderr))
		if message != "" {
			return "", errors.New(message)
		}
	}
	return "", err
}
