package util

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// nixBase32Alphabet is Nix's base32 alphabet, which leaves out e, o, t and u.
const nixBase32Alphabet = "0123456789abcdfghijklmnpqrsvwxyz"

// NixSHA256 is a SHA-256 digest, given in hex as sha256sum prints it, in the
// base32 form that Nix's fetchurl takes: what nix-hash --type sha256 --base32
// prints for it. Nix's base32 has its own alphabet, and writes the digest's
// highest bits first, reading the digest's bytes as one little-endian number.
func NixSHA256(hexDigest string) (string, error) {
	digest, err := hex.DecodeString(hexDigest)
	if err != nil {
		return "", fmt.Errorf("sha256 digest %q: %w", hexDigest, err)
	}
	if len(digest) != sha256.Size {
		return "", fmt.Errorf("sha256 digest %q is %d bytes, not %d", hexDigest, len(digest), sha256.Size)
	}

	out := make([]byte, 0, (len(digest)*8-1)/5+1)
	for i := cap(out) - 1; i >= 0; i-- {
		index, shift := i*5/8, i*5%8
		group := digest[index] >> shift
		if index+1 < len(digest) {
			group |= digest[index+1] << (8 - shift)
		}
		out = append(out, nixBase32Alphabet[group&0x1f])
	}
	return string(out), nil
}
