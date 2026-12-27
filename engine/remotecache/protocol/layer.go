package protocol

import (
	"time"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// ExportLayer is one layer of a chain.
type ExportLayer struct {
	Descriptor  ocispecs.Descriptor
	Description string
	CreatedAt   *time.Time
	// Computed is set when the export computed the layer's blob: it diffed
	// and compressed the layer's snapshot, or converted the snapshot's
	// stored blob to the export's compression. It is clear when the export
	// used a blob that already existed, such as a pulled image layer's or
	// one an earlier export computed.
	Computed bool
}

// The media types of a listing and of its content blobs, the two ways a layer
// travels other than as a tar (engine/snapshots).
const (
	MediaTypeListing     = "application/vnd.dagger.listing.v1.tar"
	MediaTypeListingZstd = MediaTypeListing + "+zstd"
	MediaTypeContent     = "application/vnd.dagger.content.v1"
	MediaTypeContentZstd = MediaTypeContent + "+zstd"
)

// IsListing reports whether desc is a listing.
func IsListing(desc ocispecs.Descriptor) bool {
	return desc.MediaType == MediaTypeListing || desc.MediaType == MediaTypeListingZstd
}

// IsContent reports whether desc is a content blob.
func IsContent(desc ocispecs.Descriptor) bool {
	return desc.MediaType == MediaTypeContent || desc.MediaType == MediaTypeContentZstd
}
