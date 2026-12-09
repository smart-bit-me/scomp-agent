//go:build !fakeshellonly

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const persistUnitName = "scomp.service"

func persistAgent(server, mode, hostname string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("scomp persist requires Linux with systemd")
	}
	if info, err := os.Stat("/run/systemd/system"); err != nil || !info.IsDir() {
		return fmt.Errorf("scomp persist requires a running systemd system")
	}
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return fmt.Errorf("scomp persist requires systemctl: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return fmt.Errorf("cannot locate the user home directory: set HOME to an absolute path")
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		config = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(config) {
		return fmt.Errorf("XDG_CONFIG_HOME must be an absolute path")
	}
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot locate the current binary: %w", err)
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return fmt.Errorf("cannot resolve the current binary path: %w", err)
	}
	environment := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	for _, name := range []string{"XDG_CONFIG_HOME", "TMUX_TMPDIR", "TMPDIR", "SCREENDIR"} {
		if value, ok := os.LookupEnv(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	unit := persistUnit(binary, []string{"--server", server, "--mode", mode, "--hostname", hostname, "--no-qr"}, environment)
	unitPath := filepath.Join(config, "systemd", "user", persistUnitName)
	run := func(args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, systemctl, append([]string{"--user"}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemctl --user %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	if err := installPersistUnit(unitPath, unit, run); err != nil {
		return err
	}
	fmt.Printf("User service created or updated: %s\n", unitPath)
	fmt.Println("scomp is running in the background. It will start when you log in.")
	fmt.Println("Logs: journalctl --user -u scomp.service -f")
	fmt.Println("Stop and disable: systemctl --user disable --now scomp.service")
	fmt.Println("For initial pairing, stop the service and run scomp in a terminal.")
	return nil
}

func persistUnit(binary string, args, environment []string) string {
	var unit strings.Builder
	unit.WriteString("[Unit]\nDescription=Scomp agent\n\n[Service]\nType=simple\nWorkingDirectory=%h\n")
	for _, value := range environment {
		fmt.Fprintf(&unit, "Environment=%s\n", quoteSystemd(value))
	}
	// The colon disables environment variable expansion in command arguments.
	fmt.Fprintf(&unit, "ExecStart=:%s", quoteSystemd(binary))
	for _, arg := range args {
		fmt.Fprintf(&unit, " %s", quoteSystemd(arg))
	}
	unit.WriteString("\nRestart=always\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n")
	return unit.String()
}

// Escape systemd specifiers, quotes, and control characters.
func quoteSystemd(value string) string {
	value = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t", "%", "%%").Replace(value)
	return "\"" + value + "\""
}

func installPersistUnit(path, unit string, run func(...string) error) error {
	if err := run("show-environment"); err != nil {
		return fmt.Errorf("cannot connect to the systemd user manager; run scomp persist from a user login session: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("cannot create the user service directory: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".scomp-service-*")
	if err != nil {
		return fmt.Errorf("cannot create the user service file: %w", err)
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(unit); err != nil {
		file.Close()
		return fmt.Errorf("cannot write the user service: %w", err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("cannot update the user service: %w", err)
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", persistUnitName}, {"restart", persistUnitName}} {
		if err := run(args...); err != nil {
			return fmt.Errorf("user service saved at %s: %w", path, err)
		}
	}
	return nil
}
