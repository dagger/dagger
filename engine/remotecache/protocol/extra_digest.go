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
	// ExtraDigestLabelLookupOnly marks a digest made from what a call was
	// given, not from what its result holds, as a module's implementation
	// digest is: it names the source a module was built from, and not the
	// runtime that build gave. A call finds a result by it, and it never says
	// that two results are one value. It labels the same digest as the
	// ExtraDigestLabelContent entry it restricts.
	ExtraDigestLabelLookupOnly = "lookup-only"
	// ExtraDigestLabelValue is the V of the value that an ID was taken over,
	// where the recipe digest names another: two runs of one call have one
	// recipe and can hold two values. A load of the ID looks for that value
	// first. It never says that two results are one value.
	ExtraDigestLabelValue = "value"
	// ExtraDigestLabelPlatform labels the identity of a result declared as made
	// for a platform, which is made from its call.
	ExtraDigestLabelPlatform = "platform"
)

// ExtraDigest is a digest that names a value besides its recipe, or that finds
// it (FindsOnly).
type ExtraDigest struct {
	Digest digest.Digest
	Label  string
}

// FindsOnly reports whether extras label dig as one that finds a result and says
// nothing of the value that it holds. Results that are found by one such digest
// can hold different values, so it never puts them in one class, whatever other
// label it has.
func FindsOnly(extras []ExtraDigest, dig digest.Digest) bool {
	for _, extra := range extras {
		if extra.Digest != dig {
			continue
		}
		switch extra.Label {
		case ExtraDigestLabelLookupOnly, ExtraDigestLabelValue, ExtraDigestLabelPlatform:
			return true
		}
	}
	return false
}
