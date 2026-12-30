package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
)

const gitTagRefPrefix = "refs/tags/"

// GitTag is one tag as a repository lists it.
type GitTag struct {
	// Name is the full name of the ref, under refs/tags/.
	Name string
	// Object is what the ref points at: the tag object of an annotated tag.
	Object string
	// Peeled is what the tag finally names: Object itself, unless that is a tag
	// object. It is usually a commit, but may be a tree or a blob.
	Peeled string
}

// GitTags is every tag of a repository as it was at one time, sorted by name.
// Whatever needs a repository's tags is handed one listing of them, so that all
// of it sees the same tags and no part has to ask the repository again.
type GitTags []GitTag

// ListGitTags returns the tags a listing of refs has.
func ListGitTags(remote *gitutil.Remote) GitTags {
	var tags GitTags
	peeled := map[string]string{}
	for _, ref := range remote.Refs {
		if !strings.HasPrefix(ref.Name, gitTagRefPrefix) {
			continue
		}
		if name, ok := strings.CutSuffix(ref.Name, "^{}"); ok {
			peeled[name] = ref.SHA
			continue
		}
		tags = append(tags, GitTag{Name: ref.Name, Object: ref.SHA, Peeled: ref.SHA})
	}
	for i := range tags {
		if sha, ok := peeled[tags[i].Name]; ok {
			tags[i].Peeled = sha
		}
	}
	slices.SortFunc(tags, func(a, b GitTag) int { return strings.Compare(a.Name, b.Name) })
	return tags
}

// WithUpstream adds the tags of the remote that a repository resolves the names
// it lacks through. A name that both have is the repository's own.
func (tags GitTags) WithUpstream(upstream GitTags) GitTags {
	merged := slices.Clone(tags)
	for _, tag := range upstream {
		if _, ok := tags.Get(tag.Name); !ok {
			merged = append(merged, tag)
		}
	}
	slices.SortFunc(merged, func(a, b GitTag) int { return strings.Compare(a.Name, b.Name) })
	return merged
}

// Get returns the tag of a full name.
func (tags GitTags) Get(name string) (GitTag, bool) {
	i, ok := slices.BinarySearchFunc(tags, name, func(tag GitTag, name string) int {
		return strings.Compare(tag.Name, name)
	})
	if !ok {
		return GitTag{}, false
	}
	return tags[i], true
}

// Lookup returns the tag that a short or a full name means, as
// gitutil.Remote.Lookup understands names.
func (tags GitTags) Lookup(name string) (GitTag, bool) {
	if tag, ok := tags.Get("refs/" + strings.TrimPrefix(name, "refs/")); ok {
		return tag, true
	}
	return tags.Get(gitTagRefPrefix + strings.TrimPrefix(name, gitTagRefPrefix))
}

// persistedGitTag is a GitTag as JSON has it. Git allows names that aren't
// UTF-8, which a JSON string can't hold.
type persistedGitTag struct {
	Name   []byte `json:"name"`
	Object string `json:"object"`
	Peeled string `json:"peeled,omitempty"`
}

// JSONValue returns the tags as a value that one call can give another.
func (tags GitTags) JSONValue() (*JSONValue, error) {
	persisted := make([]persistedGitTag, len(tags))
	for i, tag := range tags {
		persisted[i] = persistedGitTag{Name: []byte(tag.Name), Object: tag.Object}
		if tag.Peeled != tag.Object {
			persisted[i].Peeled = tag.Peeled
		}
	}
	data, err := json.Marshal(persisted)
	if err != nil {
		return nil, fmt.Errorf("encode git tags: %w", err)
	}
	return &JSONValue{Data: data}, nil
}

// GitTagsFromJSONValue returns the tags that GitTags.JSONValue encoded.
func GitTagsFromJSONValue(value *JSONValue) (GitTags, error) {
	var persisted []persistedGitTag
	if err := json.Unmarshal(value.Data, &persisted); err != nil {
		return nil, fmt.Errorf("decode git tags: %w", err)
	}
	tags := make(GitTags, len(persisted))
	for i, tag := range persisted {
		tags[i] = GitTag{Name: string(tag.Name), Object: tag.Object, Peeled: tag.Peeled}
		if tag.Peeled == "" {
			tags[i].Peeled = tag.Object
		}
	}
	return tags, nil
}

// Digest identifies the tags by their names and by what each points at, so an
// annotated tag made anew at the same commit is another one.
func (tags GitTags) Digest() digest.Digest {
	inputs := []string{"GitTags"}
	for _, tag := range tags {
		inputs = append(inputs, tag.Name, tag.Object, tag.Peeled)
	}
	return hashutil.HashStrings(inputs...)
}
