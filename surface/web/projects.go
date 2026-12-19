package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/surfacewire"
)

type projectPathRequest struct {
	Path          string `json:"path"`
	EnvironmentID string `json:"environmentId,omitempty"`
}

func decodeProjectRequest(writer http.ResponseWriter, request *http.Request, allowQueryPath bool) (projectPathRequest, bool) {
	if allowQueryPath && request.ContentLength == 0 && !hasJSONContentType(request) {
		if path := strings.TrimSpace(request.URL.Query().Get("path")); path != "" {
			return projectPathRequest{
				Path:          path,
				EnvironmentID: queryEnvID(request),
			}, true
		}
	}
	body, err := readRequestBody(writer, request)
	if err != nil {
		writeRequestBodyError(writer, err)
		return projectPathRequest{}, false
	}
	var input projectPathRequest
	if err := json.Unmarshal(body, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, errors.New("path must be a string"))
		return projectPathRequest{}, false
	}
	if strings.TrimSpace(input.EnvironmentID) == "" {
		input.EnvironmentID = queryEnvID(request)
	}
	return input, true
}

func handleProjectAdd(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		input, ok := decodeProjectRequest(writer, request, false)
		if !ok {
			return
		}
		envID, err := resolveEnvID(input.EnvironmentID)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		project, err := surfacewire.AddProjectInEnv(request.Context(), api, envID, input.Path)
		if err != nil {
			if errors.Is(err, surfacewire.ErrInvalidRequest) {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
			writeApplicationError(writer, err)
			return
		}
		writeJSON(writer, http.StatusCreated, map[string]any{"project": project})
	}
}

func handleProjectRemove(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		input, ok := decodeProjectRequest(writer, request, true)
		if !ok {
			return
		}
		envID, err := resolveEnvID(input.EnvironmentID)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		if err := surfacewire.RemoveProjectInEnv(request.Context(), api, envID, input.Path); err != nil {
			if errors.Is(err, surfacewire.ErrInvalidRequest) {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
			writeApplicationError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"ok": true})
	}
}
