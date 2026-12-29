package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
)

func launchAgentPath(dir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", desktopID(dir)+".plist"), nil
}

func loginStartEnabled(dir string) bool {
	path, err := launchAgentPath(dir)
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func setLoginStart(dir string, enabled bool) error {
	path, err := launchAgentPath(dir)
	if err != nil {
		return err
	}
	if !enabled {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<plist version="1.0"><dict><key>Label</key><string>` + desktopID(dir) + `</string><key>ProgramArguments</key><array>`)
	for _, arg := range []string{exe, "--background", "--agent-dir", dir} {
		b.WriteString("<string>")
		if err := xml.EscapeText(&b, []byte(arg)); err != nil {
			return err
		}
		b.WriteString("</string>")
	}
	b.WriteString(`</array><key>RunAtLoad</key><true/></dict></plist>`)
	return writePrivateFile(path, b.Bytes())
}
