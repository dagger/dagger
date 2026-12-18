package clientidentity

import (
	"encoding/base32"
	"encoding/base64"
	"errors"
	"strings"
)

const digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

var peerEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// PeerID formats a wire fingerprint for people. Use Syncthing's device ID
// layout: four 13-digit chunks with one Luhn mod 32 check digit each.
// The input is Dagger's public key fingerprint, not a TLS certificate.
func PeerID(fingerprint string) (string, error) {
	if !ValidFingerprint(fingerprint) {
		return "", errors.New("invalid peer fingerprint")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(fingerprint, "sha256:"))
	encoded := peerEncoding.EncodeToString(raw)
	var groups []string
	for len(encoded) > 0 {
		block := encoded[:13]
		encoded = encoded[13:]
		sum := 0
		for i, c := range block {
			n := strings.IndexRune(digits, c) * (1 + i%2)
			sum += n/32 + n%32
		}
		groups = append(groups, block[:7], block[7:]+string(digits[(32-sum%32)%32]))
	}
	return strings.Join(groups, "-"), nil
}

// ParsePeerID returns the canonical fingerprint used for authentication.
// Keep accepting fingerprints printed by earlier CLIs.
func ParsePeerID(id string) (string, error) {
	if ValidFingerprint(id) {
		return id, nil
	}
	invalid := errors.New("invalid peer ID: copy the full output of dagger identity")
	if len(id) != 63 {
		return "", invalid
	}
	id = strings.ToUpper(id)
	groups := strings.Split(id, "-")
	if len(groups) != 8 {
		return "", invalid
	}
	var encoded strings.Builder
	for i, g := range groups {
		if len(g) != 7 {
			return "", invalid
		}
		encoded.WriteString(g[:7-i%2])
	}
	raw, err := peerEncoding.DecodeString(encoded.String())
	if err != nil {
		return "", invalid
	}
	fp := "sha256:" + base64.RawURLEncoding.EncodeToString(raw)
	// Re-encoding verifies the check digits and the unused padding bits.
	if canonical, err := PeerID(fp); err != nil || canonical != id {
		return "", invalid
	}
	return fp, nil
}
