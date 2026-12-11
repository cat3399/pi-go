package surfacewire

import (
	"context"

	"github.com/cat3399/pi-go/internal/application"
	protocolv1 "github.com/cat3399/pi-go/internal/protocol/v1"
)

type BackendInfo struct {
	LoginStatus  string                      `json:"loginStatus"`
	ID           string                      `json:"id"`
	Name         string                      `json:"name"`
	Path         string                      `json:"path"`
	LoginCommand string                      `json:"loginCommand"`
	RemoteDelete bool                        `json:"remoteDelete"`
	Settings     application.BackendSettings `json:"settings"`
}

func Backends(api application.API) ([]BackendInfo, error) {
	list, err := api.ListBackends()
	if err != nil {
		return nil, err
	}
	result := make([]BackendInfo, 0, len(list))
	for _, v := range list {
		result = append(result, BackendInfo{LoginStatus: v.LoginStatus, ID: v.ID, Name: v.Name, Path: v.Path, LoginCommand: v.LoginCommand, RemoteDelete: v.RemoteDelete, Settings: v.Settings})
	}
	return result, nil
}

func ProbeBackend(ctx context.Context, api application.API, id, login string) (map[string]any, error) {
	v, err := api.ProbeBackend(ctx, id, login)
	if err != nil {
		return nil, err
	}
	logins := make([]map[string]string, 0, len(v.Logins))
	for _, l := range v.Logins {
		logins = append(logins, map[string]string{"id": l.ID, "name": l.Name})
	}
	return map[string]any{"version": v.Version, "loginStatus": v.LoginStatus, "loadSession": v.LoadSession, "capabilities": v.Capabilities, "logins": logins, "modelError": v.ModelError, "models": protocolv1.BackendModels(v.Models)}, nil
}
