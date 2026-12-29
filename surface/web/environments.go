package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/env"
)

func environmentRoutes(mux *http.ServeMux, api application.API, workerWS http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/environments", handleEnvironmentsList(api))
	mux.HandleFunc("POST /api/v1/environments", handleEnvironmentSave(api))
	mux.HandleFunc("PUT /api/v1/environments/{id}", handleEnvironmentSave(api))
	mux.HandleFunc("DELETE /api/v1/environments/{id}", handleEnvironmentDelete(api))
	mux.HandleFunc("POST /api/v1/environments/{id}/test", handleEnvironmentTestByID(api))
	mux.HandleFunc("POST /api/v1/environments/test", handleEnvironmentTestConfig(api))
	mux.HandleFunc("POST /api/v1/environments/worker-token", handleWorkerPairingToken(api.CreateWorkerPairingToken))
	mux.HandleFunc("POST /api/v1/environments/worker-register", handleWorkerPairingToken(func(ctx context.Context, cfg env.Config) (string, env.Info, error) {
		return api.RegisterWorker(ctx, cfg.ID)
	}))
	mux.HandleFunc("POST /api/v1/environments/worker-rotate", handleWorkerPairingToken(func(ctx context.Context, cfg env.Config) (string, env.Info, error) {
		return api.RotateWorkerToken(ctx, cfg.ID)
	}))
	mux.HandleFunc("DELETE /api/v1/environments/{id}/registration", handleCancelWorkerRegistration(api))
	mux.HandleFunc("POST "+workerRevokePath, handleWorkerRevoke(api))
	mux.HandleFunc("GET "+WorkerWebSocketPath, handleWorkerWebSocket(api, workerWS))
}

func handleEnvironmentsList(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, _ *http.Request) {
		envs := api.ListEnvironments()
		if envs == nil {
			envs = []env.Info{}
		}
		writeJSON(writer, http.StatusOK, map[string]any{"environments": envs})
	}
}

func handleEnvironmentSave(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := readRequestBody(writer, request)
		if err != nil {
			writeRequestBodyError(writer, err)
			return
		}
		var cfg env.Config
		if err := json.Unmarshal(body, &cfg); err != nil {
			writeAPIError(writer, http.StatusBadRequest, fmt.Errorf("invalid JSON: %w", err))
			return
		}
		pathID := strings.TrimSpace(request.PathValue("id"))
		if pathID != "" {
			if strings.TrimSpace(cfg.ID) == "" {
				cfg.ID = pathID
			} else if strings.TrimSpace(cfg.ID) != pathID {
				writeAPIError(writer, http.StatusBadRequest, errors.New("environment id in path does not match body"))
				return
			}
		}
		info, err := api.SaveEnvironment(request.Context(), cfg)
		if err != nil {
			writeEnvironmentError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"environment": info})
	}
}

func handleEnvironmentDelete(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		id := strings.TrimSpace(request.PathValue("id"))
		if err := api.DeleteEnvironment(request.Context(), id); err != nil {
			writeEnvironmentError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"deleted": true})
	}
}

func handleEnvironmentTestByID(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		id := strings.TrimSpace(request.PathValue("id"))
		info, err := api.TestEnvironment(request.Context(), id)
		if err != nil {
			writeEnvironmentTestError(writer, info, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"environment": info})
	}
}

func handleEnvironmentTestConfig(api application.API) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := readRequestBody(writer, request)
		if err != nil {
			writeRequestBodyError(writer, err)
			return
		}
		var cfg env.Config
		if err := json.Unmarshal(body, &cfg); err != nil {
			writeAPIError(writer, http.StatusBadRequest, fmt.Errorf("invalid JSON: %w", err))
			return
		}
		info, err := api.TestEnvironmentConfig(request.Context(), cfg)
		if err != nil {
			writeEnvironmentTestError(writer, info, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"environment": info})
	}
}

func handleWorkerPairingToken(issue func(context.Context, env.Config) (string, env.Info, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := readRequestBody(writer, request)
		if err != nil {
			writeRequestBodyError(writer, err)
			return
		}
		var cfg env.Config
		if err := json.Unmarshal(body, &cfg); err != nil {
			writeAPIError(writer, http.StatusBadRequest, fmt.Errorf("invalid JSON: %w", err))
			return
		}
		token, info, err := issue(request.Context(), cfg)
		if err != nil {
			writeEnvironmentError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"token": token, "environment": info})
	}
}

// This route requires the same authenticated server client that registered the
// device. The worker credential alone only authorizes revocation.
func handleCancelWorkerRegistration(api application.API) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(w, r)
		if err != nil {
			writeRequestBodyError(w, err)
			return
		}
		var input struct {
			Token string `json:"token"`
		}
		if json.Unmarshal(body, &input) != nil || input.Token == "" {
			writeAPIError(w, http.StatusBadRequest, errors.New("missing registration token"))
			return
		}
		if err := api.CancelWorkerRegistration(r.Context(), r.PathValue("id"), input.Token); err != nil {
			writeEnvironmentError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleWorkerRevoke(api application.API) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || token == "" {
			writeAPIError(w, http.StatusUnauthorized, env.ErrAccessDenied)
			return
		}
		if err := api.RevokeWorker(r.Context(), token); err != nil {
			if errors.Is(err, env.ErrAccessDenied) {
				writeAPIError(w, http.StatusUnauthorized, err)
				return
			}
			writeEnvironmentError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleWorkerWebSocket(api application.API, workerWS http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if workerWS != nil {
			workerWS(writer, request)
			return
		}
		if provider, ok := api.(interface{ EnvManager() *env.Manager }); ok {
			if mgr := provider.EnvManager(); mgr != nil {
				mgr.AcceptWorkerWebSocket(writer, request)
				return
			}
		}
		writeAPIError(writer, http.StatusServiceUnavailable, errors.New("worker websocket endpoint unavailable"))
	}
}

func queryEnvID(request *http.Request) string {
	query := request.URL.Query()
	if value := strings.TrimSpace(query.Get("env")); value != "" {
		return value
	}
	return strings.TrimSpace(query.Get("environmentId"))
}

func resolveEnvID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return env.LocalID, nil
	}
	if err := env.ValidateID(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func writeEnvironmentErrorIfMatched(writer http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, env.ErrWorkerIDTaken):
		writeAPIError(writer, http.StatusConflict, err)
		return true
	case errors.Is(err, env.ErrInvalidConfig), errors.Is(err, env.ErrUnsupported):
		writeAPIError(writer, http.StatusBadRequest, err)
		return true
	case errors.Is(err, env.ErrNotFound):
		writeAPIError(writer, http.StatusNotFound, err)
		return true
	case errors.Is(err, env.ErrAccessDenied):
		writeAPIError(writer, http.StatusForbidden, err)
		return true
	case errors.Is(err, env.ErrOffline):
		writeAPIError(writer, http.StatusServiceUnavailable, err)
		return true
	default:
		return false
	}
}

func writeEnvironmentError(writer http.ResponseWriter, err error) {
	if writeEnvironmentErrorIfMatched(writer, err) {
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeAPIError(writer, http.StatusNotFound, err)
		return
	}
	writeAPIError(writer, http.StatusInternalServerError, err)
}

func writeEnvironmentTestError(writer http.ResponseWriter, info env.Info, err error) {
	switch {
	case errors.Is(err, env.ErrInvalidConfig), errors.Is(err, env.ErrUnsupported):
		writeAPIError(writer, http.StatusBadRequest, err)
	case errors.Is(err, env.ErrNotFound):
		writeAPIError(writer, http.StatusNotFound, err)
	case errors.Is(err, env.ErrAccessDenied):
		writeAPIError(writer, http.StatusForbidden, err)
	case errors.Is(err, env.ErrOffline):
		if info.ID != "" {
			writeJSON(writer, http.StatusServiceUnavailable, map[string]any{"error": err.Error(), "environment": info})
			return
		}
		writeAPIError(writer, http.StatusServiceUnavailable, err)
	default:
		if info.ID != "" {
			writeJSON(writer, http.StatusBadGateway, map[string]any{"error": err.Error(), "environment": info})
			return
		}
		writeAPIError(writer, http.StatusBadGateway, err)
	}
}
