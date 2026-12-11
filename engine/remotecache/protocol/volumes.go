package protocol

import (
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
)

// A cache volume travels between engines as copies of its files. When a
// session ends, its engine saves a copy of each cache volume its steps used.
// When a later run of the same check is claimed, the service sends its engine
// the copies those volumes start from, and the engine fills the volumes it
// doesn't have before the first step mounts them.
//
// A copy is a set of objects in the blob store, each named by its digest:
// the manifest, which lists the volume's files, and the data objects that
// hold their contents. Only engines read what is in them
// (engine/volumecopy). A copy shares objects with the one it builds on, so
// a save uploads only what changed.

// VolumeName names a cache volume the same way on every engine: by what
// names it on one (cachevolumedir.Identity), and by the engine's platform, as
// "linux/amd64", because engines of different platforms don't exchange
// copies.
//
// Mergeable says that the pipeline marked the volume mergeable (cacheVolume's
// mergeable argument), and it names the volume as Sharing and Owner do: a
// volume marked mergeable, and the volume with the same key without the mark,
// are two volumes with copies of their own. A file of a copy of a mergeable
// volume may be added to another copy of it that lacks the file.
type VolumeName struct {
	Namespace string `json:"namespace,omitempty"`
	Key       string `json:"key"`
	Sharing   string `json:"sharing,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Source    string `json:"source,omitempty"`
	Mergeable bool   `json:"mergeable,omitempty"`
	Platform  string `json:"platform"`
}

// VolumeObject is one object of a copy. Address is where to download it, in
// a copy the service sends, and nil in one an engine saves.
type VolumeObject struct {
	Digest  digest.Digest      `json:"digest"`
	Size    int64              `json:"size"`
	Address *dagql.BlobAddress `json:"address,omitempty"`
}

// VolumeCopy is a copy of a volume: all the objects it needs, its manifest
// first. From says which run saved it, for traces and logs, in a copy the
// service sends.
type VolumeCopy struct {
	Volume  VolumeName     `json:"volume"`
	Objects []VolumeObject `json:"objects"`
	From    string         `json:"from,omitempty"`
}

// FillVolumes sends an engine the copies that a claimed check's volumes start
// from, the one to load first first. The engine answers at once, and then
// fills the volumes. It ignores a copy for another platform, and one of a
// volume that it has or is filling already.
//
// The service may send several copies of one volume, the base first. If the
// volume is mergeable (VolumeName.Mergeable), the engine fills it from the base,
// and adds to it the files of each of the others that the volume lacks: it never
// replaces or removes a file. A later copy of a volume that is not mergeable is
// ignored.
type FillVolumes struct {
	Copies []VolumeCopy `json:"copies"`
}

// FillingVolumes is the engine's reply to FillVolumes.
type FillingVolumes struct{}

// SaveVolume tells the service of a copy the engine has made, and asks where
// to upload the objects the service doesn't have. Claims are those whose
// sessions used the volume.
type SaveVolume struct {
	Copy   VolumeCopy `json:"copy"`
	Claims []string   `json:"claims"`
}

// VolumeUploads is the service's reply to SaveVolume: a presigned PUT for
// each object it lacks, one that isn't new included, or why it doesn't want
// the copy.
type VolumeUploads struct {
	URLs     map[digest.Digest]string `json:"urls,omitempty"`
	Declined string                   `json:"declined,omitempty"`
}

// SavedVolume tells the service that the uploads for a SaveVolume ended: Save
// is that message's ID, and Failed says why one failed, if any did. The
// service keeps the copy only if none did.
type SavedVolume struct {
	Save   uint64 `json:"save"`
	Failed string `json:"failed,omitempty"`
}

// VolumeSaved is the service's reply to SavedVolume. Unless the uploads
// failed, the engine's next copy of the volume may build on this one.
type VolumeSaved struct{}
