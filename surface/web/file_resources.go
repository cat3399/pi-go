package web

import (
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
)

var windowsAbsolutePath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

func handleFileIndex(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		cwd := strings.TrimSpace(query.Get("cwd"))
		if cwd == "" {
			cwd = strings.TrimSpace(query.Get("root"))
		}
		if !isAbsoluteFilePath(cwd) {
			writeAPIError(writer, http.StatusBadRequest, errors.New("cwd must be an absolute path"))
			return
		}
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		search := query.Get("q")
		if search == "" && !query.Has("q") {
			search = query.Get("query")
		}
		var result application.FileIndexResult
		if envID == env.LocalID {
			result, err = api.QueryFileIndex(request.Context(), cwd, search)
		} else {
			result, err = api.QueryFileIndexInEnv(request.Context(), envID, cwd, search)
		}
		if err != nil {
			writeFileResourceError(writer, err)
			return
		}
		if result.HasQuery {
			writeJSON(writer, http.StatusOK, map[string]any{"matches": result.Matches})
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"files": result.Files, "truncated": result.Truncated})
	}
}

func handleGitStatus(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		cwd := strings.TrimSpace(request.URL.Query().Get("cwd"))
		if !isAbsoluteFilePath(cwd) {
			writeAPIError(writer, http.StatusBadRequest, errors.New("cwd must be an absolute path"))
			return
		}
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		var result application.GitStatus
		if envID == env.LocalID {
			result, err = api.GetGitStatus(request.Context(), cwd)
		} else {
			result, err = api.GetGitStatusInEnv(request.Context(), envID, cwd)
		}
		if err != nil {
			writeFileResourceError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	}
}

func handleGitDiff(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		cwd := strings.TrimSpace(request.URL.Query().Get("cwd"))
		filePath := strings.TrimSpace(request.URL.Query().Get("path"))
		if !isAbsoluteFilePath(cwd) {
			writeAPIError(writer, http.StatusBadRequest, errors.New("cwd must be an absolute path"))
			return
		}
		if !isAbsoluteFilePath(filePath) {
			writeAPIError(writer, http.StatusBadRequest, errors.New("path must be an absolute path"))
			return
		}
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		var result application.GitFileDiff
		if envID == env.LocalID {
			result, err = api.GetGitFileDiff(request.Context(), cwd, filePath)
		} else {
			result, err = api.GetGitFileDiffInEnv(request.Context(), envID, cwd, filePath)
		}
		if err != nil {
			writeFileResourceError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	}
}

func isAbsoluteFilePath(value string) bool {
	return value != "" && (env.IsAbsPath(env.PathStylePOSIX, value) || env.IsAbsPath(env.PathStyleWindows, value))
}

func writeFileResourceError(writer http.ResponseWriter, err error) {
	if writeEnvironmentErrorIfMatched(writer, err) {
		return
	}
	switch {
	case errors.Is(err, application.ErrResourceAccessDenied):
		writeAPIError(writer, http.StatusForbidden, errors.New("Access denied"))
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(writer, http.StatusNotFound, errors.New("Directory not found"))
	case errors.Is(err, application.ErrPathNotDirectory):
		writeAPIError(writer, http.StatusBadRequest, errors.New("Not a directory"))
	default:
		writeAPIError(writer, http.StatusInternalServerError, err)
	}
}
