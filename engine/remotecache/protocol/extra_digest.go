package protocol

import "github.com/opencontainers/go-digest"

// The labels of an ExtraDigest.
const (
	ExtraDigestLabelContent = "content"
	// ExtraDigestLabelReplacedContent keeps a content digest that a later
	// one replaced: it still names the result.
	ExtraDigestLabelReplacedContent = "replaced-content"
	// ExtraDigestLabelManifest names a result by the list of files a call
	// reads, with the mode and object ID of each, which its field knows before
	// it runs. Two calls that read the same list read the same files, so one
	// finds the other's result by this digest whatever their receivers are. A
	// content digest, by contrast, is known only after the call has run.
	ExtraDigestLabelManifest = "manifest"
)

// ExtraDigest is a digest that names a value besides its recipe.
type ExtraDigest struct {
	Digest digest.Digest
	Label  string
}
