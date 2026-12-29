package main

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"sync/atomic"

	pigo "github.com/cat3399/pi-go"
	wails "github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

func desktopID(dir string) string {
	key := sha256.Sum256([]byte(dir))
	return fmt.Sprintf("com.pi-go.desktop.%x", key[:8])
}

func showDesktop(window *wails.WebviewWindow) {
	if window == nil {
		return
	}
	if window.IsMinimised() {
		window.UnMinimise()
	}
	window.Show()
	window.Focus()
}

func installSharingTray(app *wails.App, window *wails.WebviewWindow, s *SharingService, background bool) {
	tray := app.SystemTray.New()
	if icon, err := pigo.Sources.ReadFile("surface/web/_frontend/public/icons/icon-192.png"); err == nil {
		tray.SetIcon(icon)
	}
	if runtime.GOOS == "windows" {
		tray.OnClick(func() { showDesktop(window) })
	}
	menu := app.NewMenu()
	menu.Add("打开 pi-go").OnClick(func(*wails.Context) { showDesktop(window) })
	menu.AddSeparator()
	status := menu.Add("正在连接…").SetEnabled(false)
	menu.Add("暂停全部共享").OnClick(func(*wails.Context) {
		state, _ := s.Snapshot()
		for _, item := range state.Devices {
			if item.State != "paused" {
				if err := s.SetEnabled(item.Endpoint, false); err != nil {
					app.Dialog.Error().SetMessage(err.Error()).Show()
				}
			}
		}
		showDesktop(window)
	})
	menu.AddSeparator()
	menu.Add("退出 pi-go").OnClick(func(*wails.Context) { app.Quit() })
	tray.SetMenu(menu)
	var resident atomic.Bool
	window.RegisterHook(events.Common.WindowClosing, func(e *wails.WindowEvent) {
		if app.Context().Err() != nil {
			return
		}
		if resident.Load() {
			e.Cancel()
			window.Hide()
		} else if runtime.GOOS == "darwin" {
			// AppKit can also count hiding the status item as closing the last
			// window during launch. Quit only on an actual window close.
			e.Cancel()
			app.Quit()
		}
	})
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*wails.ApplicationEvent) {
		go func() {
			for {
				select {
				case <-app.Context().Done():
					return
				case <-s.changed:
				}
				if app.Context().Err() != nil {
					return
				}
				state, err := s.Snapshot()
				online, active := 0, 0
				for _, item := range state.Devices {
					if item.State == "online" {
						online++
					}
					if item.State != "paused" && item.State != "error" {
						active++
					}
				}
				if active > 0 {
					msg := fmt.Sprintf("共享本机 · %d / %d 台服务器在线", online, active)
					status.SetLabel(msg)
					tray.SetTooltip("pi-go · " + msg)
					tray.Show()
					resident.Store(true)
				} else {
					wasActive := resident.Swap(false)
					tray.Hide()
					if background || err != nil || (wasActive && !window.IsVisible()) {
						showDesktop(window)
					}
				}
				background = false
				app.Event.Emit("pi:sharing-changed")
			}
		}()
	})
}
