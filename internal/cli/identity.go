package cli

import (
	"os"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// identity is who this process talks to the relay as. Source is "flag", "env" or "file";
// Path is the config file for "flag" and "file", empty for "env".
type identity struct{ URL, Token, Source, Path string }

// resolveIdentity picks the identity: --config, else PEERPULSE_RELAY plus
// PEERPULSE_TOKEN, else $PEERPULSE_CONFIG, else the per-user default file.
// Half of the environment pair is an error, never a fallback to a file.
func resolveIdentity(a *parsed) (*identity, error) {
	source := "flag"
	if !a.has("config") {
		url, token := os.Getenv("PEERPULSE_RELAY"), os.Getenv("PEERPULSE_TOKEN")
		switch {
		case url != "" && token != "":
			if !p.Token.MatchString(token) {
				return nil, fail("PEERPULSE_TOKEN is not a valid agent token.")
			}
			return &identity{URL: url, Token: token, Source: "env"}, nil
		case url != "":
			return nil, fail("PEERPULSE_RELAY is set but PEERPULSE_TOKEN is not. Set both, or neither.")
		case token != "":
			return nil, fail("PEERPULSE_TOKEN is set but PEERPULSE_RELAY is not. Set both, or neither.")
		}
		source = "file"
	}
	path, err := configPath(a)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fail("No agent config at " + path + ". Join first: peerpulse join CODE --relay URL")
	}
	if info.IsDir() {
		return nil, fail(path + " is a folder. Give the identity file that peerpulse join made.")
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	return &identity{cfg.URL, cfg.Token, source, path}, nil
}
