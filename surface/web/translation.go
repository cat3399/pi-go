package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/translation"
)

func translationRoutes(mux *http.ServeMux, api application.API) {
	mux.HandleFunc("GET /api/v1/translation/settings", func(w http.ResponseWriter, _ *http.Request) {
		view, err := api.GetTranslationSettings()
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("PUT /api/v1/translation/settings", func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(w, r)
		if err != nil {
			writeRequestBodyError(w, err)
			return
		}
		var update translation.SettingsUpdate
		if err := json.Unmarshal(body, &update); err != nil {
			writeAPIError(w, http.StatusBadRequest, errors.New("翻译配置 JSON 无效"))
			return
		}
		view, err := api.SaveTranslationSettings(update)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("POST /api/v1/translation/translate", func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(w, r)
		if err != nil {
			writeRequestBodyError(w, err)
			return
		}
		var req translation.TranslateRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writeAPIError(w, http.StatusBadRequest, errors.New("翻译请求 JSON 无效"))
			return
		}
		result, err := api.TranslateThinking(r.Context(), req)
		if err != nil {
			if errors.Is(err, context.Canceled) || r.Context().Err() == context.Canceled {
				w.WriteHeader(499)
				return
			}
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("POST /api/v1/translation/test", func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(w, r)
		if err != nil {
			writeRequestBodyError(w, err)
			return
		}
		var req struct {
			Settings translation.SettingsUpdate `json:"settings"`
			Sample   string                     `json:"sample,omitempty"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeAPIError(w, http.StatusBadRequest, errors.New("测试请求 JSON 无效"))
			return
		}
		result, err := api.TestTranslation(r.Context(), req.Settings, req.Sample)
		if err != nil {
			if errors.Is(err, context.Canceled) || r.Context().Err() == context.Canceled {
				w.WriteHeader(499)
				return
			}
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}
