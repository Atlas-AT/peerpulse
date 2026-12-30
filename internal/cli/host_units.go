package cli

import (
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	unitName    = "peerpulse-relay"
	launchLabel = "io.peerpulse.relay"
)

// service is how this machine keeps the relay running: the file to write and the commands that start it.
type service struct {
	Kind    string     // "systemd-user", "systemd" or "launchd"
	Path    string     // unit or plist file
	Body    string     // its content
	Start   [][]string // run in order; a failing launchctl bootout is ignored
	Restart []string   // also run on every init, so a changed unit or binary takes effect (bootstrap already restarts launchd)
}

// relayService is the relay's service; argv is the relay command line.
func relayService(argv []string) (*service, error) { return userService("relay", argv) }

// userService picks the service peerpulse-LABEL (launchd io.peerpulse.LABEL) for this OS and user.
// argv is its command line.
func userService(label string, argv []string) (*service, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	name, launch, desc := "peerpulse-"+label, "io.peerpulse."+label, "PeerPulse "+label
	switch {
	case goos == "darwin":
		uid := itoa(euid())
		path := filepath.Join(home, "Library", "LaunchAgents", launch+".plist")
		return &service{"launchd", path, plist(launch, argv), [][]string{
			{"launchctl", "bootout", "gui/" + uid + "/" + launch},
			{"launchctl", "bootstrap", "gui/" + uid, path}}, nil}, nil
	case goos == "linux" && euid() == 0:
		return &service{"systemd", filepath.Join(systemRoot, "etc", "systemd", "system", name+".service"),
			unit(desc, argv, "DynamicUser=yes\nStateDirectory=peerpulse\n", "multi-user.target"), [][]string{
				{"systemctl", "daemon-reload"},
				{"systemctl", "enable", "--now", name}}, []string{"systemctl", "restart", name}}, nil
	case goos == "linux":
		return &service{"systemd-user", filepath.Join(home, ".config", "systemd", "user", name+".service"),
			unit(desc, argv, "", "default.target"), [][]string{
				{"systemctl", "--user", "daemon-reload"},
				{"systemctl", "--user", "enable", "--now", name}}, []string{"systemctl", "--user", "restart", name}}, nil
	}
	return nil, fail("peerpulse sets up services on Linux and macOS only.")
}

// serviceStatus is the read-only command that succeeds while the service runs.
func serviceStatus(kind string) []string {
	switch kind {
	case "launchd":
		return []string{"launchctl", "print", "gui/" + itoa(euid()) + "/" + launchLabel}
	case "systemd":
		return []string{"systemctl", "is-active", unitName}
	}
	return []string{"systemctl", "--user", "is-active", unitName}
}

func unit(desc string, argv []string, extra, wantedBy string) string {
	quoted := make([]string, len(argv))
	for i, s := range argv {
		quoted[i] = s
		if strings.ContainsAny(s, " \t\"\\") { // shortcut: % and $ are not escaped; such paths are not expected
			quoted[i] = strconv.Quote(s)
		}
	}
	return "[Unit]\nDescription=" + desc + "\nAfter=network-online.target\nWants=network-online.target\n\n" +
		"[Service]\nExecStart=" + strings.Join(quoted, " ") + "\nRestart=always\nRestartSec=2\n" + extra +
		"\n[Install]\nWantedBy=" + wantedBy + "\n"
}

func plist(label string, argv []string) string {
	var args strings.Builder
	for _, s := range argv {
		args.WriteString("\t\t<string>" + html.EscapeString(s) + "</string>\n")
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + label + `</string>
	<key>ProgramArguments</key>
	<array>
` + args.String() + `	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
</dict>
</plist>
`
}
