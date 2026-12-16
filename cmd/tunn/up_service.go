package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"strconv"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/usersvc"
)

// ── service install / uninstall ─────────────────────────────────────────────

// installUpService writes and starts the platform's user service running
// `<exe> _up --port <port> --relay <relay>` (plus `--exit-port <exitPort>`
// when explicitly set and `--log <path>` on Windows).
func installUpService(exe string, port, exitPort int, relay string, log io.Writer) (path, mode string, err error) {
	home, herr := upUserHome()
	if herr != nil || home == "" {
		return "", "", fmt.Errorf("cannot resolve the home directory: %v", herr)
	}
	argv := []string{exe, "_up", "--port", strconv.Itoa(port), "--relay", relay}
	if exitPort > 0 {
		argv = append(argv, "--exit-port", strconv.Itoa(exitPort))
	}
	spec := usersvc.Spec{
		Description: "tunn up (local device runtime and browser proxy)",
		UnitName:    upUnitName,
		LaunchLabel: upLaunchLabel,
		Argv:        argv,
		Env:         upServiceEnv(),
		LogPath:     upLogPath(),
	}
	opt := usersvc.Options{Run: upRunService, Log: log}

	switch upGOOS {
	case "linux":
		if !upSystemdReachable() {
			return "", "", errors.New("systemd --user is not reachable here; use `tunn up -f` for foreground mode")
		}
		p, err := usersvc.InstallSystemd(home, spec, opt)
		return p, "systemd", err
	case "darwin":
		if !upLaunchdReachable() {
			return "", "", errors.New("the launchd GUI domain is not reachable here; use `tunn up -f` for foreground mode")
		}
		p, err := usersvc.InstallLaunchd(home, spec, opt)
		return p, "launchd", err
	case "windows":
		if !upSchtasksReachable() {
			return "", "", errors.New("Windows Task Scheduler (schtasks) is not reachable here; use `tunn up -f` for foreground mode")
		}
		userID, err := upCurrentUserID()
		if err != nil || userID == "" {
			return "", "", fmt.Errorf("cannot resolve the current user ID: %v", err)
		}
		spec.Argv = append(spec.Argv, "--log", spec.LogPath)
		p, err := usersvc.InstallSchtasks(env.StateDir(), userID, spec, opt)
		return p, "schtasks", err
	default:
		return "", "", fmt.Errorf("tunn up is not supported on %s", upGOOS)
	}
}

func currentUserID() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	if u.Uid != "" {
		return u.Uid, nil
	}
	return u.Username, nil
}

func uninstallUpService() ([]string, error) {
	home, err := upUserHome()
	if err != nil || home == "" {
		return nil, nil
	}
	switch upGOOS {
	case "linux":
		return usersvc.UninstallSystemd(home, upUnitName, upRunService)
	case "darwin":
		return usersvc.UninstallLaunchd(home, upLaunchLabel, upRunService)
	case "windows":
		return usersvc.UninstallSchtasks(env.StateDir(), upUnitName, upRunService)
	}
	return nil, nil
}

// removeLegacyWebService opportunistically stops and removes a leftover
// pre-rename caller web unit if one is installed on disk.
func removeLegacyWebService() ([]string, error) {
	legacyUnit := strings.Join([]string{"tunn", "web"}, "-")
	legacyLabel := strings.Join([]string{"sh", "tunn", "web"}, ".")
	home, err := upUserHome()
	if err != nil || home == "" {
		return nil, nil
	}
	switch upGOOS {
	case "linux":
		if !usersvc.FileExists(usersvc.UnitPath(home, legacyUnit)) {
			return nil, nil
		}
		return usersvc.UninstallSystemd(home, legacyUnit, upRunService)
	case "darwin":
		if !usersvc.FileExists(usersvc.PlistPath(home, legacyLabel)) {
			return nil, nil
		}
		return usersvc.UninstallLaunchd(home, legacyLabel, upRunService)
	case "windows":
		if !usersvc.FileExists(usersvc.TaskXMLPath(env.StateDir(), legacyUnit)) {
			return nil, nil
		}
		return usersvc.UninstallSchtasks(env.StateDir(), legacyUnit, upRunService)
	}
	return nil, nil
}

// upServiceEnv is the environment carried into the unit. It deliberately does
// NOT include SSH_AUTH_SOCK: the daemon relies on the standard user environment
// and ~/.ssh/config.
func upServiceEnv() map[string]string {
	m := map[string]string{
		"TUNN_CACHE": env.CacheDir(),
		"TUNN_STATE": env.StateDir(),
		"TUNN_DATA":  env.DataDir(),
	}
	if ssh := strings.TrimSpace(os.Getenv("TUNN_SSH")); ssh != "" {
		m["TUNN_SSH"] = ssh
	}
	if p := os.Getenv("PATH"); p != "" {
		m["PATH"] = p
	}
	return m
}

func detectInstalledUpService() (installed bool, mode, unitPath string) {
	if home, err := upUserHome(); err == nil && home != "" {
		switch {
		case usersvc.FileExists(usersvc.UnitPath(home, upUnitName)):
			return true, "systemd", usersvc.UnitPath(home, upUnitName)
		case usersvc.FileExists(usersvc.PlistPath(home, upLaunchLabel)):
			return true, "launchd", usersvc.PlistPath(home, upLaunchLabel)
		}
	}
	if taskXML := usersvc.TaskXMLPath(env.StateDir(), upUnitName); usersvc.FileExists(taskXML) {
		return true, "schtasks", taskXML
	}
	return false, "none", ""
}
