//go:build !fakeshellonly

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPersistUnitSystemdSyntax(t *testing.T) {
	if os.Getenv("SCOMP_TEST_SYSTEMD_VERIFY") != "1" {
		t.Skip("set SCOMP_TEST_SYSTEMD_VERIFY=1 to check the unit with systemd-analyze")
	}
	if runtime.GOOS != "linux" {
		t.Skip("systemd is available on Linux")
	}
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze is not installed")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home with space%")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(home, "$scomp")
	if err := os.Symlink("/usr/bin/true", binary); err != nil {
		t.Fatal(err)
	}
	unit := persistUnit(binary, []string{"--hostname", `host with space%${HOME}"`, "--no-qr"}, []string{"HOME=" + home})
	path := filepath.Join(dir, persistUnitName)
	if err := os.WriteFile(path, []byte(unit), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, analyze, "--user", "--man=no", "verify", path).CombinedOutput()
	if err != nil || len(output) != 0 {
		t.Fatalf("systemd rejected the unit: %v\n%s\n%s", err, output, unit)
	}
}

func TestPersistUnitEscapesPathsAndOptions(t *testing.T) {
	unit := persistUnit(`/home/test user/100%/$bin/scomp`,
		[]string{"--server", `wss://example.test/agent?q=%20&value=${HOME}`, "--hostname", "host\"\n[Install]\nWantedBy=other.target", "--no-qr"},
		[]string{`HOME=/home/test user`, `PATH=/home/test user/bin:/usr/bin`, `TMUX_TMPDIR=/tmp/100%/$USER`, "SCREENDIR=/tmp/a\\b\tc"})
	for _, want := range []string{
		`WorkingDirectory=%h`,
		`Environment="PATH=/home/test user/bin:/usr/bin"`,
		`Environment="TMUX_TMPDIR=/tmp/100%%/$USER"`,
		`Environment="SCREENDIR=/tmp/a\\b\tc"`,
		`ExecStart=:"/home/test user/100%%/$bin/scomp" "--server" "wss://example.test/agent?q=%%20&value=${HOME}"`,
		`"--hostname" "host\"\n[Install]\nWantedBy=other.target" "--no-qr"`,
		"Restart=always\nRestartSec=5\n",
		"WantedBy=default.target\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit does not contain %q:\n%s", want, unit)
		}
	}
	if strings.Count(unit, "\n[Install]\n") != 1 {
		t.Fatalf("an option added a unit section:\n%s", unit)
	}
}

func TestInstallPersistUnitCreatesAndUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "systemd", "user", persistUnitName)
	for _, binary := range []string{"/old/bin/scomp", "/new path/bin/scomp"} {
		var calls [][]string
		unit := persistUnit(binary, []string{"--mode", "readonly", "--no-qr"}, nil)
		err := installPersistUnit(path, unit, func(args ...string) error {
			calls = append(calls, args)
			if args[0] != "show-environment" {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != unit {
					t.Fatalf("systemctl called before the unit was saved: %q, %v", data, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{{"show-environment"}, {"daemon-reload"}, {"enable", persistUnitName}, {"restart", persistUnitName}}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("systemctl calls = %v, want %v", calls, want)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil || len(entries) != 1 || entries[0].Name() != persistUnitName {
			t.Fatalf("unexpected service directory contents: %v, %v", entries, err)
		}
	}
}

func TestInstallPersistUnitStopsOnSystemctlFailure(t *testing.T) {
	for _, failAt := range []string{"show-environment", "daemon-reload", "enable", "restart"} {
		t.Run(failAt, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "user", persistUnitName)
			failure := errors.New("user manager failure")
			var calls []string
			err := installPersistUnit(path, "new unit", func(args ...string) error {
				calls = append(calls, args[0])
				if args[0] == failAt {
					return failure
				}
				return nil
			})
			if !errors.Is(err, failure) || calls[len(calls)-1] != failAt {
				t.Fatalf("failure was not returned: calls=%v, error=%v", calls, err)
			}
			if failAt == "show-environment" {
				if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
					t.Fatalf("directory created without a user manager: %v", err)
				}
			} else if !strings.Contains(err.Error(), path) {
				t.Fatalf("error does not show the saved unit path: %v", err)
			}
		})
	}
}

func TestInstallPersistUnitKeepsExistingFileWhenManagerUnavailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), persistUnitName)
	if err := os.WriteFile(path, []byte("existing unit"), 0600); err != nil {
		t.Fatal(err)
	}
	err := installPersistUnit(path, "new unit", func(...string) error { return errors.New("no user manager") })
	data, readErr := os.ReadFile(path)
	if err == nil || readErr != nil || string(data) != "existing unit" {
		t.Fatalf("existing unit changed: %q, %v, %v", data, err, readErr)
	}
}
