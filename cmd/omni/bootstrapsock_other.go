//go:build !linux

package main

import "log/slog"

// listenBootstrapSocket is unavailable off Linux: there is no portable way
// to read a Unix socket peer's OS user, so the loopback route stays.
func listenBootstrapSocket(string, *pluginRegistry, *slog.Logger) error {
	return errBootstrapSocketUnsupported
}
