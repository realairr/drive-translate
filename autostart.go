package main

import (
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	unit   = "drive-translate.service"
	agent  = "drive-translate"
)

// windowsCommand runs the program without a console window.
func windowsCommand(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = `"` + a + `"`
	}
	return "conhost.exe --headless " + strings.Join(quoted, " ")
}

// startupFile is the systemd user unit or the macOS launch agent.
func startupFile(system, home string, args []string) (string, string) {
	if system == "darwin" {
		var list strings.Builder
		for _, a := range args {
			list.WriteString("\t\t<string>")
			xml.EscapeText(&list, []byte(a))
			list.WriteString("</string>\n")
		}
		return filepath.Join(home, "Library", "LaunchAgents", agent+".plist"), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + agent + `</string>
	<key>ProgramArguments</key>
	<array>
` + list.String() + `	</array>
	<key>RunAtLoad</key><true/>
</dict>
</plist>
`
	}
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$")
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = `"` + escape.Replace(a) + `"`
	}
	return filepath.Join(home, ".config", "systemd", "user", unit), `[Unit]
Description=drive-translate

[Service]
ExecStart=` + strings.Join(quoted, " ") + `
Restart=on-failure
RestartSec=30

[Install]
WantedBy=default.target
`
}

func command(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// autostartOn mounts target at every sign-in from now on.
func autostartOn(target, server, cache, rclone string) error {
	// The background run cannot ask for the key or search a shell's PATH.
	key, err := configFile("key")
	if err != nil {
		return err
	}
	if _, err := os.Stat(key); err != nil {
		return fmt.Errorf("no saved key: run mount once first, without DRIVE_KEY")
	}
	if rclone, err = exec.LookPath(rclone); err != nil {
		return err
	}
	if rclone, err = filepath.Abs(rclone); err != nil {
		return err
	}
	if len(target) != 2 || target[1] != ':' {
		if target, err = filepath.Abs(target); err != nil {
			return err
		}
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	logFile := filepath.Join(filepath.Dir(key), "drive.log")
	args := []string{self, "-server", server, "-cache", cache, "-rclone", rclone, "-wait", "10m", "-log", logFile, "mount", target}
	if runtime.GOOS == "windows" {
		err = command("reg", "add", runKey, "/v", "drive-translate", "/t", "REG_SZ", "/d", windowsCommand(args), "/f")
	} else {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return herr
		}
		file, content := startupFile(runtime.GOOS, home, args)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte(content), 0644); err != nil {
			return err
		}
		if runtime.GOOS == "linux" {
			err = command("systemctl", "--user", "enable", unit)
		}
	}
	if err == nil {
		fmt.Println("The drive will be mounted at your next sign-in. Log:", logFile)
	}
	return err
}

func autostartOff() error {
	if runtime.GOOS == "windows" {
		return command("reg", "delete", runKey, "/v", "drive-translate", "/f")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		if err := command("systemctl", "--user", "disable", unit); err != nil {
			return err
		}
	}
	file, _ := startupFile(runtime.GOOS, home, nil)
	return os.Remove(file)
}
