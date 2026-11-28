package git

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
)

// authFromEnv resolves the authentication method for rawurl from the
// environment, never from the URL or the configuration file:
//
//   - https/http: KLOTHO_GIT_TOKEN as the basic-auth password (username
//     KLOTHO_GIT_USERNAME, default "x-access-token"), else
//     KLOTHO_GIT_USERNAME + KLOTHO_GIT_PASSWORD, else no auth (a public or
//     local repository).
//   - ssh: a key file (KLOTHO_GIT_SSH_KEY, decrypted with
//     KLOTHO_GIT_SSH_KEY_PASSPHRASE), else the ssh-agent.
//   - a local path or file:// URL: no auth.
func authFromEnv(rawurl string) (transport.AuthMethod, error) {
	switch {
	case isHTTPURL(rawurl):
		user := os.Getenv(EnvUsername)
		if token := os.Getenv(EnvToken); token != "" {
			if user == "" {
				user = "x-access-token"
			}
			return &githttp.BasicAuth{Username: user, Password: token}, nil
		}
		if user != "" {
			return &githttp.BasicAuth{Username: user, Password: os.Getenv(EnvPassword)}, nil
		}
		return nil, nil
	case isSSHURL(rawurl):
		user := sshUser(rawurl)
		if keyFile := os.Getenv(EnvSSHKeyFile); keyFile != "" {
			auth, err := gitssh.NewPublicKeysFromFile(user, keyFile, os.Getenv(EnvSSHKeyPassphrase))
			if err != nil {
				return nil, fmt.Errorf("git backend: load ssh key %s (%s): %w", keyFile, EnvSSHKeyFile, err)
			}
			return auth, nil
		}
		auth, err := gitssh.NewSSHAgentAuth(user)
		if err != nil {
			return nil, fmt.Errorf("git backend: ssh-agent for %s (set %s for a key file): %w", rawurl, EnvSSHKeyFile, err)
		}
		return auth, nil
	default:
		// Local path or file:// URL: no auth.
		return nil, nil
	}
}

// credentialInURL reports whether rawurl embeds a credential, which the backend
// refuses: a credential in the URL is written in plain text into the working
// copy's .git/config and leaks through every later error and log line. The
// returned hint names what was found, never the secret itself.
func credentialInURL(rawurl string) (string, bool) {
	if isHTTPURL(rawurl) || strings.HasPrefix(rawurl, "ssh://") {
		if u, err := url.Parse(rawurl); err == nil && u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				return "a password in the URL userinfo", true
			}
			// A bare ssh user (ssh://git@host) is fine; a userinfo on an http(s)
			// URL is a credential.
			if isHTTPURL(rawurl) {
				return "a username in the URL userinfo", true
			}
		}
	}
	// scp-like token forms such as x-access-token:TOKEN@host are credentials.
	if i := strings.Index(rawurl, "@"); i > 0 {
		userinfo := rawurl[:i]
		if strings.Contains(userinfo, ":") && !strings.Contains(userinfo, "://") {
			return "a credential in the URL userinfo", true
		}
	}
	return "", false
}

// defaultCachePath derives a stable working-copy path under the OS temp
// directory, unique per repository URL and branch so unrelated repositories do
// not share a clone. It lives in temp, outside any repository, so it is never
// an untracked file in a project.
func defaultCachePath(rawurl, branch string) string {
	sum := sha256.Sum256([]byte(rawurl + "\x00" + branch))
	return filepath.Join(os.TempDir(), "klotho-git-cache", hex.EncodeToString(sum[:8]))
}

func isHTTPURL(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// isSSHURL reports whether u is an ssh:// URL or scp-like syntax
// (user@host:path).
func isSSHURL(u string) bool {
	if strings.HasPrefix(u, "ssh://") {
		return true
	}
	at := strings.Index(u, "@")
	if at <= 0 {
		return false
	}
	rest := u[at+1:]
	colon := strings.Index(rest, ":")
	slash := strings.Index(rest, "/")
	return colon > 0 && (slash < 0 || colon < slash)
}

// sshUser extracts the login from an ssh URL, defaulting to "git".
func sshUser(u string) string {
	s := strings.TrimPrefix(u, "ssh://")
	at := strings.Index(s, "@")
	if at <= 0 {
		return "git"
	}
	return s[:at]
}
