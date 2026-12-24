package helper

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// The helper starts with the computer: as a systemd user service on Linux, as a launch agent on
// macOS. Both belong to the person, not to the system, and need no password.

const (
	unitName = "taskonimo-agent.service"
	label    = "com.taskonimo.agent"
)

// ErrNoService says that this computer has no service manager the helper knows.
var ErrNoService = errors.New("this computer has no systemd user services")

func servicePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", label+".plist"), nil
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		config = filepath.Join(home, ".config")
	}
	return filepath.Join(config, "systemd", "user", unitName), nil
}

// unit is the systemd service. Only the helper gets the signal to end; it then ends the agent itself.
func unit(program string, home Home) string {
	quote := func(s string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s) + `"`
	}
	return `[Unit]
Description=Taskonimo agent helper
StartLimitIntervalSec=0

[Service]
ExecStart=` + quote(program) + ` run
Environment=` + strings.ReplaceAll(quote("TASKONIMO_HOME="+string(home)), "$$", "$") + `
Restart=on-failure
RestartSec=5
KillMode=mixed
TimeoutStopSec=20

[Install]
WantedBy=default.target
`
}

func plist(program string, home Home) string {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + label + `</string>
	<key>ProgramArguments</key><array><string>` + esc(program) + `</string><string>run</string></array>
	<key>EnvironmentVariables</key><dict><key>TASKONIMO_HOME</key><string>` + esc(string(home)) + `</string></dict>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>ThrottleInterval</key><integer>10</integer>
	<key>ExitTimeOut</key><integer>20</integer>
	<key>ProcessType</key><string>Interactive</string>
	<key>StandardErrorPath</key><string>` + esc(home.path("service.log")) + `</string>
</dict>
</plist>
`
}

func command(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

// InstallService starts the helper now and with the computer; an installed one starts again. A note
// is something the person should know.
func InstallService(ctx context.Context, program string, home Home) (note string, err error) {
	path, err := servicePath()
	if err != nil {
		return "", err
	}
	content := plist(program, home)
	if runtime.GOOS != "darwin" {
		if err := command(ctx, "systemctl", "--user", "show-environment"); err != nil {
			return "", ErrNoService
		}
		content = unit(program, home)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		_ = command(ctx, "launchctl", "bootout", domain()+"/"+label)
		// The old one may need a moment to end.
		return "", again(ctx, func() error { return command(ctx, "launchctl", "bootstrap", domain(), path) })
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unitName}, {"restart", unitName}} {
		if err := command(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return "", err
		}
	}
	// Without lingering a user's services end when the person signs out.
	if u, err := user.Current(); err == nil && command(ctx, "loginctl", "enable-linger", u.Username) != nil {
		note = "The helper works only while you are signed in on this computer. To change that, run: sudo loginctl enable-linger " + u.Username
	}
	return note, nil
}

// RemoveService stops the helper and does not start it again.
func RemoveService(ctx context.Context) error {
	path, err := servicePath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	if runtime.GOOS == "darwin" {
		_ = command(ctx, "launchctl", "bootout", domain()+"/"+label)
		return os.Remove(path)
	}
	stop := command(ctx, "systemctl", "--user", "disable", "--now", unitName)
	return errors.Join(stop, os.Remove(path), command(ctx, "systemctl", "--user", "daemon-reload"))
}
