package daggercmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/dagger/dagger/internal/userconfig"
	toml "github.com/pelletier/go-toml"
)

// Aliases are local to this client. Never resolve names from the workspace
// or from an engine. Keep them distinct from full peer IDs.
var peerAlias = regexp.MustCompile("^[a-z][a-z0-9-]{0,31}$")

// Only the user's config can select a provider or define a trusted peer.
// Read it once so all aliases in one command use the same snapshot.
func readSharingConfig() (*toml.Tree, error) {
	path := userconfig.Path()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	doc, err := toml.LoadBytes(data)
	if err != nil {
		if !bytes.Contains(data, []byte("providers")) && !bytes.Contains(data, []byte("peers")) {
			return nil, nil
		}
		return nil, fmt.Errorf("invalid provider or peer config in %s", path)
	}
	return doc, nil
}

func resolvePeer(peer string) (string, error) {
	doc, err := readSharingConfig()
	if err != nil {
		return "", err
	}
	return lookupPeer(doc, peer)
}

func lookupPeer(doc *toml.Tree, peer string) (string, error) {
	if !peerAlias.MatchString(peer) {
		return clientidentity.ParsePeerID(peer)
	}
	var value any
	if doc != nil {
		value = doc.GetPath([]string{"peers", peer})
	}
	if value == nil {
		return "", fmt.Errorf("unknown peer %q: add it to [peers] in config.toml or use the full peer ID", peer)
	}
	id, _ := value.(string)
	fp, err := clientidentity.ParsePeerID(id)
	if err != nil {
		return "", fmt.Errorf("invalid ID for peer %q in config.toml: %w", peer, err)
	}
	return fp, nil
}

// Leave socket URLs (including IPv6 literals) and artifact links alone.
func splitPeerAddress(address string) (string, string, bool) {
	owner, name, ok := strings.Cut(address, "::")
	return owner, name, ok && (strings.HasPrefix(owner, "sha256:") || !strings.ContainsAny(owner, "/:=?#[]"))
}
