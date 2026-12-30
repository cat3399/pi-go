package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
)

func handleRuntimeSettingsRead(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		cwd := strings.TrimSpace(request.URL.Query().Get("cwd"))
		if envID == env.LocalID && cwd != "" {
			cwd, err = normalizeUserCWD(cwd)
			if err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		}
		snapshot, err := api.GetRuntimeSettings(request.Context(), envID, cwd)
		if err != nil {
			if writeEnvironmentErrorIfMatched(writer, err) {
				return
			}
			writeApplicationError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, snapshot)
	}
}

func handleRuntimeSettingsWrite(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := readRequestBody(writer, request)
		if err != nil {
			writeRequestBodyError(writer, err)
			return
		}
		var input struct {
			Scope         application.RuntimeSettingsScope `json:"scope"`
			EnvironmentID string                           `json:"environmentId,omitempty"`
			CWD           string                           `json:"cwd,omitempty"`
			Settings      application.RuntimeSettingsView  `json:"settings"`
		}
		if err := json.Unmarshal(body, &input); err != nil {
			writeAPIError(writer, http.StatusBadRequest, errors.New("invalid settings JSON"))
			return
		}
		rawEnv := strings.TrimSpace(input.EnvironmentID)
		if rawEnv == "" {
			rawEnv = queryEnvID(request)
		}
		envID, err := resolveEnvID(rawEnv)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		cwd := strings.TrimSpace(input.CWD)
		if envID == env.LocalID && cwd != "" {
			cwd, err = normalizeUserCWD(cwd)
			if err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		}
		saved, err := api.SaveRuntimeSettings(request.Context(), input.Scope, envID, cwd, input.Settings)
		if err != nil {
			switch {
			case errors.Is(err, application.ErrInvalidRuntimeSettings):
				writeAPIError(writer, http.StatusBadRequest, err)
			case errors.Is(err, os.ErrPermission):
				writeAPIError(writer, http.StatusForbidden, err)
			default:
				if writeEnvironmentErrorIfMatched(writer, err) {
					return
				}
				writeApplicationError(writer, err)
			}
			return
		}
		writeJSON(writer, http.StatusOK, saved)
	}
}

func handlePromptResources(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		cwd := strings.TrimSpace(request.URL.Query().Get("cwd"))
		if envID == env.LocalID {
			cwd, err = normalizeUserCWD(cwd)
			if err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		} else if cwd == "" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("cwd is required"))
			return
		}
		snapshot, err := api.ListPromptResources(request.Context(), envID, cwd)
		if err != nil {
			if writeEnvironmentErrorIfMatched(writer, err) {
				return
			}
			writeApplicationError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, snapshot)
	}
}

func handlePromptResourceContent(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		envID, err := resolveEnvID(queryEnvID(request))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		cwd := strings.TrimSpace(request.URL.Query().Get("cwd"))
		filePath := strings.TrimSpace(request.URL.Query().Get("filePath"))
		if filePath == "" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("filePath is required"))
			return
		}
		if envID == env.LocalID {
			cwd, err = normalizeUserCWD(cwd)
			if err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		} else if cwd == "" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("cwd is required"))
			return
		}
		content, err := api.ReadPromptResource(request.Context(), envID, cwd, filePath)
		if err != nil {
			if writeEnvironmentErrorIfMatched(writer, err) {
				return
			}
			switch {
			case errors.Is(err, os.ErrPermission):
				writeAPIError(writer, http.StatusForbidden, errors.New("access denied"))
			case errors.Is(err, os.ErrNotExist):
				writeAPIError(writer, http.StatusNotFound, errors.New("resource file not found"))
			default:
				writeApplicationError(writer, err)
			}
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"content": content})
	}
}

func handlePromptTemplateSave(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := readRequestBody(writer, request)
		if err != nil {
			writeRequestBodyError(writer, err)
			return
		}
		var input application.PromptTemplateSaveRequest
		if json.Unmarshal(body, &input) != nil {
			writeAPIError(writer, http.StatusBadRequest, errors.New("invalid prompt template request"))
			return
		}
		rawEnv := strings.TrimSpace(input.EnvironmentID)
		if rawEnv == "" {
			rawEnv = queryEnvID(request)
		}
		envID, err := resolveEnvID(rawEnv)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		input.EnvironmentID = envID
		if envID == env.LocalID && strings.TrimSpace(input.CWD) != "" {
			input.CWD, err = normalizeUserCWD(input.CWD)
			if err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		}
		saved, err := api.SavePromptTemplate(request.Context(), input)
		if err != nil {
			if writeEnvironmentErrorIfMatched(writer, err) {
				return
			}
			writeSkillMutationError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"success": true, "template": saved})
	}
}

func handlePromptTemplateDelete(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := readRequestBody(writer, request)
		if err != nil {
			writeRequestBodyError(writer, err)
			return
		}
		var input struct {
			CWD           string `json:"cwd"`
			FilePath      string `json:"filePath"`
			EnvironmentID string `json:"environmentId,omitempty"`
		}
		if json.Unmarshal(body, &input) != nil || strings.TrimSpace(input.FilePath) == "" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("filePath is required"))
			return
		}
		rawEnv := strings.TrimSpace(input.EnvironmentID)
		if rawEnv == "" {
			rawEnv = queryEnvID(request)
		}
		envID, err := resolveEnvID(rawEnv)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		cwd := strings.TrimSpace(input.CWD)
		if envID == env.LocalID {
			cwd, err = normalizeUserCWD(cwd)
			if err != nil {
				writeAPIError(writer, http.StatusBadRequest, err)
				return
			}
		} else if cwd == "" {
			writeAPIError(writer, http.StatusBadRequest, errors.New("cwd is required"))
			return
		}
		if err := api.DeletePromptTemplate(request.Context(), envID, cwd, input.FilePath); err != nil {
			if writeEnvironmentErrorIfMatched(writer, err) {
				return
			}
			switch {
			case errors.Is(err, os.ErrPermission):
				writeAPIError(writer, http.StatusForbidden, errors.New("access denied"))
			case errors.Is(err, os.ErrNotExist):
				writeAPIError(writer, http.StatusNotFound, errors.New("template not found"))
			default:
				writeApplicationError(writer, err)
			}
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"success": true})
	}
}
