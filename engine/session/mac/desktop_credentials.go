package mac

import (
	"errors"
	"path/filepath"
	"strings"
)

// DesktopCredentialsHandler receives credentials for the acquired desktop on
// the CLI host. The password never crosses the provider RPC.
type DesktopCredentialsHandler func(username string, password []byte, err error)

func (p *Provider) readDesktopCredentials(g *guest) (string, []byte, error) {
	dir := filepath.Dir(g.config.IdentityFile)
	var username, passwordFile string
	switch {
	case g.config.Provider == "cua":
		user, err := readBootstrapFile(dir, "username")
		if err != nil {
			return "", nil, err
		}
		username = strings.TrimSuffix(user, "\n")
		passwordFile = "password"
	case p.useDefault && g.config.Provider == "ssh" && g.config.RegistrationPin != "":
		endpoint, err := localMacEndpoint(g.endpoint)
		if err != nil {
			return "", nil, err
		}
		username = endpoint.User.Username()
		passwordFile = "desktop-password"
	default:
		return "", nil, nil
	}
	if !localSSHUser.MatchString(username) {
		return "", nil, errors.New("invalid local Mac desktop username")
	}
	password, err := readBootstrapFile(dir, passwordFile)
	if err != nil {
		return username, nil, err
	}
	password = strings.TrimSuffix(password, "\n")
	if password == "" || strings.ContainsAny(password, "\x00\r\n") {
		return username, nil, errors.New("invalid local Mac desktop password file")
	}
	return username, []byte(password), nil
}
