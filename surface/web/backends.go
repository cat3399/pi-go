package web

import (
	"encoding/json"
	"net/http"

	"github.com/cat3399/pi-go/internal/application"
	"github.com/cat3399/pi-go/internal/surfacewire"
)

func backendRoutes(mux *http.ServeMux, api application.API) {
	mux.HandleFunc("GET /api/v1/backends", func(w http.ResponseWriter, r *http.Request) {
		result, err := surfacewire.Backends(api)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("PUT /api/v1/backends/{id}", func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(w, r)
		if err != nil {
			writeRequestBodyError(w, err)
			return
		}
		var settings application.BackendSettings
		if err = json.Unmarshal(body, &settings); err == nil {
			err = api.SaveBackend(r.PathValue("id"), settings)
		}
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, struct{}{})
	})
	mux.HandleFunc("POST /api/v1/backends/{id}/probe", func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(w, r)
		if err != nil {
			writeRequestBodyError(w, err)
			return
		}
		var request struct{ Login string }
		if err := json.Unmarshal(body, &request); err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		result, err := surfacewire.ProbeBackend(r.Context(), api, r.PathValue("id"), request.Login)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}
