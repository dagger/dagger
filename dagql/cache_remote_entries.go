package dagql

import (
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/opencontainers/go-digest"
)

// An entry of one cache names the same value as an entry of another by its
// recipe: the recipe digest of its call frame. The remote cache's store has an
// entry for each recipe that an engine has a copy of, and an engine's cache finds
// by its recipe index the entry that a merged record lands on.

// CacheID is an engine cache's identity: the random ID its persistence
// database keeps across the engine's restarts.
type CacheID string

// CloudCacheID is the sending cache an engine's merges name: the Cloud, whose
// copy of an entry is the entry's Cloud holding (cache_cloud_holding.go).
const CloudCacheID = cloudCacheID

// ImageCacheID is the sending cache of the merge of the engine image's
// entries, which the engine makes at start. The image's copy of an entry is the
// entry's image holding. It is never reported to the Cloud nor renewed, and the
// engine never exports an entry it holds: every engine built from the image has
// it.
const ImageCacheID = imageCacheID

const (
	cloudCacheID CacheID = "cloud"
	imageCacheID CacheID = "image"
)

// HolderKey names one entry of one engine cache: the cache's identity and the
// entry's result number there.
type HolderKey struct {
	Cache  CacheID
	Number uint64
}

// RemoteTerm is an operation's self digest over its ordered structural inputs.
type RemoteTerm struct {
	Self   digest.Digest
	Inputs []digest.Digest
}

// indexRecipeLocked makes res the entry of recipe. Requires egraphMu for
// writing.
func (c *Cache) indexRecipeLocked(recipe digest.Digest, res *sharedResult) {
	if c.entriesByRecipe == nil {
		c.entriesByRecipe = make(map[digest.Digest]sharedResultID)
	}
	c.entriesByRecipe[recipe] = res.id
	res.recipeKeys = append(res.recipeKeys, recipe)
	c.noteSavedEntryLocked(res.id)
}

// unindexRecipesLocked removes the recipe keys that still name res. Requires
// egraphMu for writing.
func (c *Cache) unindexRecipesLocked(res *sharedResult) {
	for _, recipe := range res.recipeKeys {
		if c.entriesByRecipe[recipe] == res.id {
			deleteCounted(c.entriesByRecipe, recipe, &c.graphSlack.entriesByRecipe)
		}
	}
	res.recipeKeys = nil
	c.noteSavedEntryLocked(res.id)
}

// RemoteGraphCall is a call that another cache reports, as an e-graph is told it:
// its recipe, its request and its content are digests of the value it gave, and
// find it. It reports false for one that says nothing. The spans carry no input
// provenance; only persistence and debugging read it.
//
// Whoever keeps an e-graph of the calls of many caches (egraph.Group) teaches it
// by this, as a Cache does its own.
func RemoteGraphCall(recipe, request, content digest.Digest, term *RemoteTerm) (*egraph.Call, bool) {
	var extras []call.ExtraDigest
	if request != "" && request != recipe {
		extras = append(extras, call.ExtraDigest{Digest: request})
	}
	if content != "" {
		extras = append(extras, call.ExtraDigest{Digest: content, Label: call.ExtraDigestLabelContent})
	}
	var self digest.Digest
	var inputs []digest.Digest
	if term != nil {
		self, inputs = term.Self, term.Inputs
	}
	return graphCall(recipe, extras, self, inputs, nil), recipe != "" || len(extras) > 0
}

// EntryRecipe returns a recipe that names the entry numbered number in the
// cache's recipe index. It reports false when the cache has no such entry, or no
// recipe names it.
func (c *Cache) EntryRecipe(number uint64) (digest.Digest, bool) {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.entryRecipeLocked(number)
}

// entryRecipeLocked is EntryRecipe's answer. Requires egraphMu.
func (c *Cache) entryRecipeLocked(number uint64) (digest.Digest, bool) {
	entry := c.resultsByID[sharedResultID(number)]
	if entry == nil || len(entry.recipeKeys) == 0 {
		return "", false
	}
	return entry.recipeKeys[0], true
}
