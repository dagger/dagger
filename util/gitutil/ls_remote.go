package gitutil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

type Remote struct {
	Refs    []*Ref
	Symrefs map[string]string

	// override what HEAD points to, if set
	Head *Ref
}

type Ref struct {
	// Name is the fully resolved ref name, e.g. refs/heads/main or refs/tags/v1.0.0 or a commit SHA
	Name string

	// SHA is the commit SHA the ref points to
	SHA string
}

// encodedRemote is a Remote as JSON holds it. Git allows ref names that aren't
// UTF-8, and a JSON string can't hold those: each is also given as bytes, which
// the name is read from.
type encodedRemote struct {
	Refs    []*encodedRef
	Symrefs map[string]string
	// SymrefBytes are the symrefs of which either name isn't UTF-8.
	SymrefBytes []encodedSymref `json:",omitempty"`
	Head        *encodedRef
}

type encodedRef struct {
	Name      string
	NameBytes []byte `json:",omitempty"`
	SHA       string
}

type encodedSymref struct {
	Name, Target []byte
}

func encodeRef(ref *Ref) *encodedRef {
	if ref == nil {
		return nil
	}
	encoded := &encodedRef{Name: ref.Name, SHA: ref.SHA}
	if !utf8.ValidString(ref.Name) {
		encoded.NameBytes = []byte(ref.Name)
	}
	return encoded
}

func (encoded *encodedRef) decode() *Ref {
	if encoded == nil {
		return nil
	}
	if encoded.NameBytes != nil {
		return &Ref{Name: string(encoded.NameBytes), SHA: encoded.SHA}
	}
	return &Ref{Name: encoded.Name, SHA: encoded.SHA}
}

// EncodeRemote returns remote as JSON that DecodeRemote reads back with every
// name as it is.
func EncodeRemote(remote *Remote) ([]byte, error) {
	if remote == nil {
		return []byte("null"), nil
	}
	encoded := encodedRemote{Symrefs: remote.Symrefs, Head: encodeRef(remote.Head)}
	if remote.Refs != nil {
		encoded.Refs = make([]*encodedRef, len(remote.Refs))
		for i, ref := range remote.Refs {
			encoded.Refs[i] = encodeRef(ref)
		}
	}
	for name, target := range remote.Symrefs {
		if !utf8.ValidString(name) || !utf8.ValidString(target) {
			encoded.SymrefBytes = append(encoded.SymrefBytes, encodedSymref{Name: []byte(name), Target: []byte(target)})
		}
	}
	if len(encoded.SymrefBytes) > 0 {
		encoded.Symrefs = maps.Clone(remote.Symrefs)
		for _, symref := range encoded.SymrefBytes {
			delete(encoded.Symrefs, string(symref.Name))
		}
		slices.SortFunc(encoded.SymrefBytes, func(a, b encodedSymref) int { return bytes.Compare(a.Name, b.Name) })
	}
	return json.Marshal(encoded)
}

// DecodeRemote returns the remote that EncodeRemote encoded.
func DecodeRemote(data []byte) (*Remote, error) {
	var encoded encodedRemote
	if err := json.Unmarshal(data, &encoded); err != nil {
		return nil, err
	}
	remote := &Remote{Symrefs: encoded.Symrefs, Head: encoded.Head.decode()}
	if encoded.Refs != nil {
		remote.Refs = make([]*Ref, len(encoded.Refs))
		for i, ref := range encoded.Refs {
			remote.Refs[i] = ref.decode()
		}
	}
	for _, symref := range encoded.SymrefBytes {
		if remote.Symrefs == nil {
			remote.Symrefs = map[string]string{}
		}
		remote.Symrefs[string(symref.Name)] = string(symref.Target)
	}
	return remote, nil
}

// RefNotFoundError reports that a repository advertises no ref matching a
// name, as opposed to a failure to list the repository's refs at all.
type RefNotFoundError struct {
	Target string
}

func (err *RefNotFoundError) Error() string {
	return fmt.Sprintf("repository does not contain ref %q", err.Target)
}

func (r *Ref) ShortName() string {
	if IsCommitSHA(r.Name) {
		return r.Name
	}
	if name, ok := strings.CutPrefix(r.Name, "refs/heads/"); ok {
		return name
	}
	if name, ok := strings.CutPrefix(r.Name, "refs/tags/"); ok {
		return name
	}
	if name, ok := strings.CutPrefix(r.Name, "refs/remotes/"); ok {
		return name
	}
	if name, ok := strings.CutPrefix(r.Name, "refs/"); ok {
		return name
	}
	return r.Name
}

func (r *Ref) Digest() digest.Digest {
	return hashutil.HashStrings(r.Name, r.SHA)
}

func (cli *GitCLI) LsRemote(ctx context.Context, remote string) (*Remote, error) {
	out, err := cli.Run(ctx,
		"ls-remote",
		"--symref",
		remote,
	)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(out), "\n")

	refs := make([]*Ref, 0, len(lines))
	symrefs := make(map[string]string)

	for _, line := range lines {
		k, v, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}

		if target, ok := strings.CutPrefix(k, "ref: "); ok {
			// this is a symref, record it for later
			symrefs[v] = target
		} else {
			// normal ref
			refs = append(refs, &Ref{SHA: k, Name: v})
		}
	}

	return &Remote{
		Refs:    refs,
		Symrefs: symrefs,
	}, nil
}

func (remote *Remote) Digest() digest.Digest {
	inputs := []string{}
	for _, ref := range remote.Refs {
		inputs = append(inputs, "ref", ref.Digest().String(), "\x00")
	}
	if remote.Head != nil {
		inputs = append(inputs, "head", remote.Head.Digest().String(), "\x00")
	}
	return hashutil.HashStrings(inputs...)
}

func (remote *Remote) withRefs(refs []*Ref) *Remote {
	return &Remote{
		Refs:    refs,
		Symrefs: remote.Symrefs,
		Head:    remote.Head,
	}
}

func (remote *Remote) Tags() *Remote {
	var tags []*Ref
	for _, ref := range remote.Refs {
		if !strings.HasPrefix(ref.Name, "refs/tags/") {
			continue // skip non-tags
		}
		if strings.HasSuffix(ref.Name, "^{}") {
			continue // skip unpeeled tags, we'll include the peeled version instead
		}
		tags = append(tags, ref)
	}
	return remote.withRefs(tags)
}

func (remote *Remote) Branches() *Remote {
	var branches []*Ref
	for _, ref := range remote.Refs {
		if !strings.HasPrefix(ref.Name, "refs/heads/") {
			continue // skip non-branches
		}
		branches = append(branches, ref)
	}
	return remote.withRefs(branches)
}

func (remote *Remote) Filter(patterns []string) *Remote {
	if len(patterns) == 0 {
		return remote
	}
	var refs []*Ref
	for _, ref := range remote.Refs {
		matched := false
		for _, pattern := range patterns {
			ok, _ := gitTailMatch(pattern, ref.Name)
			if ok {
				matched = true
				break
			}
		}
		if matched {
			refs = append(refs, ref)
		}
	}
	return remote.withRefs(refs)
}

func (remote *Remote) ShortNames() []string {
	names := make([]string, len(remote.Refs))
	for i, ref := range remote.Refs {
		names[i] = ref.ShortName()
	}
	return names
}

func (remote *Remote) Get(name string) (result *Ref) {
	for _, ref := range remote.Refs {
		if ref.Name == name {
			return ref
		}
	}
	return nil
}

// Lookup looks up a ref by name, simulating git-checkout semantics.
// It handles full refs, partial refs, commits, symrefs, HEAD resolution, etc.
// A name matching no ref reports a *RefNotFoundError.
func (remote *Remote) Lookup(target string) (result *Ref, _ error) {
	isHead := target == "HEAD"
	if isHead && remote.Head != nil && remote.Head.Name != "" {
		// resolve HEAD to a specific ref
		target = remote.Head.Name
	}

	if IsCommitSHA(target) {
		return &Ref{SHA: target}, nil
	}

	// simulate git-checkout semantics, and make sure to select exactly the right ref
	var (
		partialRef   = "refs/" + strings.TrimPrefix(target, "refs/")
		headRef      = "refs/heads/" + strings.TrimPrefix(target, "refs/heads/")
		tagRef       = "refs/tags/" + strings.TrimPrefix(target, "refs/tags/")
		peeledTagRef = tagRef + "^{}"
	)
	var match, headMatch, tagMatch *Ref

	for _, ref := range remote.Refs {
		switch ref.Name {
		case headRef:
			headMatch = ref
		case tagRef:
			if tagMatch == nil {
				clone := *ref
				tagMatch = &clone
			}
		case peeledTagRef:
			clone := *ref
			clone.Name = tagRef
			tagMatch = &clone
		case partialRef:
			match = ref
		case target:
			match = ref
		}
	}
	// git-checkout prefers branches in case of ambiguity
	if match == nil {
		match = headMatch
	}
	if match == nil {
		match = tagMatch
	}
	if match == nil {
		return nil, &RefNotFoundError{Target: target}
	}
	if !IsCommitSHA(match.SHA) {
		return nil, fmt.Errorf("invalid commit sha %q for %q", match.SHA, match.Name)
	}

	// clone the match to avoid weirdly mutating later
	clone := *match
	match = &clone

	// resolve symrefs to get the right ref result
	if ref, ok := remote.Symrefs[match.Name]; ok {
		match.Name = ref
	} else if match.Name == "HEAD" {
		// A detached HEAD has no ref name. Keeping "HEAD" would make a
		// later checkout update its initial branch instead of detaching.
		match.Name = ""
	}

	if isHead && remote.Head != nil && remote.Head.SHA != "" {
		if !IsCommitSHA(remote.Head.SHA) {
			return nil, fmt.Errorf("invalid commit sha %q for %q", remote.Head.SHA, "HEAD")
		}
		match.SHA = remote.Head.SHA
	}

	return match, nil
}
