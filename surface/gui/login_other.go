//go:build !darwin && !windows

package main

import "errors"

func loginStartEnabled(string) bool { return false }
func setLoginStart(string, bool) error {
	return errors.New("当前系统不支持登录时自动启动")
}
