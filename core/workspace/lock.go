package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/dagger/dagger/util/hashutil"
	"github.com/dagger/dagger/util/lockfile"
)

const (
	LockDirName = ".dagger"

	LockFileName       = "dagger.lock"
	LegacyLockFileName = "lock"
	LegacyLockFilePath = LockDirName + "/" + LegacyLockFileName

	CoreLockNamespace      = ""
	LockOperationOCILatest = "oci-latest"
	LockOperationOCISHA    = "oci-sha"
	LockOperationGitLatest = "git-latest"
	LockOperationGitSHA    = "git-sha"
	LockOperationVanityURL = "vanity-url"

	LatestReleaseVersion  = "v1.0.0-beta.11"
	VersionQueriesVersion = "v1.0.0-beta.12"
)

// ErrGitLockIdentityConflict indicates that transport-specific entries for the
// same Git repository contain different values and cannot be normalized safely.
var ErrGitLockIdentityConflict = errors.New("conflicting Git lock identities")

// CanonicalLockFilePath maps the legacy .dagger/lock path to its dagger.lock
// sibling. Other paths are already canonical.
func CanonicalLockFilePath(lockFile string) string {
	if lockFile == "" {
		return ""
	}
	lockFile = filepath.Clean(lockFile)
	if filepath.Base(lockFile) != LegacyLockFileName {
		return lockFile
	}
	lockDir := filepath.Dir(lockFile)
	if filepath.Base(lockDir) != LockDirName {
		return lockFile
	}
	canonicalDir := filepath.Dir(lockDir)
	if canonicalDir == "." {
		return LockFileName
	}
	return filepath.Join(canonicalDir, LockFileName)
}

// LegacyLockFilePathForCanonical returns the legacy lockfile path that used to
// sit next to a canonical dagger.lock.
func LegacyLockFilePathForCanonical(lockFile string) string {
	lockDir := filepath.Dir(CanonicalLockFilePath(lockFile))
	return filepath.Join(lockDir, LegacyLockFilePath)
}

// LookupEntry is a structured lockfile lookup tuple.
type LookupEntry struct {
	Namespace string
	Operation string
	Inputs    []any
	Value     string
}

// LookupOption is an optional input to a lock operation. Options are encoded
// as ordered key-value pairs after the required positional inputs.
type LookupOption struct {
	Name  string
	Value any
}

// LookupInputs combines required positional inputs with optional named inputs.
func LookupInputs(required []any, options ...LookupOption) []any {
	inputs := append([]any(nil), required...)
	if len(options) == 0 {
		return inputs
	}
	pairs := make([]any, 0, len(options))
	for _, option := range options {
		pairs = append(pairs, []any{option.Name, option.Value})
	}
	return append(inputs, pairs...)
}

// ParseLookupInputs separates required positional inputs from optional named
// inputs.
func ParseLookupInputs(inputs []any) ([]any, map[string]any, error) {
	required := inputs
	options := map[string]any{}
	if len(inputs) == 0 {
		return required, options, nil
	}
	optionStart := len(inputs)
	for optionStart > 0 {
		pair, ok := inputs[optionStart-1].([]any)
		if !ok || len(pair) != 2 {
			break
		}
		name, ok := pair[0].(string)
		if !ok || name == "" {
			break
		}
		optionStart--
	}
	for _, rawPair := range inputs[optionStart:] {
		pair, ok := rawPair.([]any)
		if !ok {
			return nil, nil, fmt.Errorf("invalid lock option")
		}
		name := pair[0].(string)
		if _, exists := options[name]; exists {
			return nil, nil, fmt.Errorf("duplicate lock option %q", name)
		}
		options[name] = pair[1]
	}
	return inputs[:optionStart], options, nil
}

// Lock is the workspace lockfile wrapper.
type Lock struct {
	mu   sync.RWMutex
	file *lockfile.Lockfile
	// read is what file held before the first lookup was set in it, or nil if none was.
	// It is never changed.
	read *lockfile.Lockfile
}

// ParseLock parses dagger.lock data.
func ParseLock(data []byte) (*Lock, error) {
	file, err := lockfile.Parse(data)
	if err != nil {
		return nil, err
	}

	// Git transports are local access details, not part of a repository's
	// identity. Rebuild parsed locks so legacy transport-qualified entries remain
	// readable and the next lockfile write uses the canonical scheme-less key.
	normalized := lockfile.New()
	for _, entry := range file.Entries() {
		inputs := normalizeLookupInputs(entry.Operation, entry.Inputs)
		if existing, ok := normalized.Get(entry.Namespace, entry.Operation, inputs); ok && existing != entry.Value {
			return nil, fmt.Errorf(
				"%w: different values for %s inputs %v: %q and %q",
				ErrGitLockIdentityConflict,
				entry.Operation,
				inputs,
				existing,
				entry.Value,
			)
		}
		if err := normalized.Set(entry.Namespace, entry.Operation, inputs, entry.Value); err != nil {
			return nil, err
		}
	}
	return &Lock{file: normalized}, nil
}

// FutureLockfileVersionError turns an unsupported future lockfile version into
// actionable engine upgrade guidance. It returns nil for all other parse errors.
func FutureLockfileVersionError(err error) error {
	var versionErr *lockfile.UnsupportedVersionError
	if !errors.As(err, &versionErr) || !versionErr.IsNewer() {
		return nil
	}
	return fmt.Errorf(
		"lockfile version %q is newer than supported version %q; upgrade Dagger to continue",
		versionErr.Version,
		versionErr.Supported,
	)
}

// LockfileMergeConflictError turns lockfile conflict markers into actionable
// guidance. It returns nil for all other parse errors.
func LockfileMergeConflictError(err error) error {
	if errors.Is(err, lockfile.ErrMergeConflict) {
		return fmt.Errorf(
			"workspace lockfile contains merge conflict markers; resolve the conflict before running Dagger",
		)
	}
	if errors.Is(err, ErrGitLockIdentityConflict) {
		return fmt.Errorf("workspace lockfile contains conflicting pins for the same Git repository; resolve the conflict before running Dagger: %w", err)
	}
	return nil
}

// NewLock returns an empty workspace lock.
func NewLock() *Lock {
	return &Lock{file: lockfile.New()}
}

// Marshal serializes lock entries.
func (l *Lock) Marshal() ([]byte, error) {
	if l == nil {
		return nil, fmt.Errorf("nil lock")
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.file == nil {
		return nil, fmt.Errorf("nil lock")
	}
	return l.file.Marshal()
}

// Digest digests the lock's entries. It is empty when there are none.
func (l *Lock) Digest() (string, error) {
	data, err := l.Marshal()
	if err != nil || len(data) == 0 {
		return "", err
	}
	return hashutil.HashStrings(string(data)).String(), nil
}

// Clone returns a deep copy of the lock. It decodes nothing: a lock's entries
// are already in their canonical form.
func (l *Lock) Clone() (*Lock, error) {
	if l == nil {
		return NewLock(), nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return &Lock{file: l.file.Clone(), read: l.read}, nil
}

// Merge applies all entries from other onto l.
func (l *Lock) Merge(other *Lock) error {
	if l == nil {
		return fmt.Errorf("nil lock")
	}
	l.mu.RLock()
	initialized := l.file != nil
	l.mu.RUnlock()
	if !initialized {
		return fmt.Errorf("nil lock")
	}
	if other == nil {
		return nil
	}
	entries := other.Entries()
	for _, entry := range entries {
		if err := l.SetLookup(entry.Namespace, entry.Operation, entry.Inputs, entry.Value); err != nil {
			return err
		}
	}
	return nil
}

// GetLookup retrieves the value for a generic lookup tuple.
func (l *Lock) GetLookup(namespace, operation string, inputs []any) (string, bool) {
	if l == nil {
		return "", false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.file == nil {
		return "", false
	}
	value, ok := l.file.Get(namespace, operation, normalizeLookupInputs(operation, inputs))
	if !ok {
		return "", false
	}
	return value, true
}

// LookupName names a lookup of a lock, for NamedLookup to find it again. The name of one in
// the core namespace leaves that out, as every name did before there were others: the cache
// keeps names.
func LookupName(namespace, operation string, inputs []any) (string, error) {
	tuple := []any{operation, normalizeLookupInputs(operation, inputs)}
	if namespace != CoreLockNamespace {
		tuple = append([]any{namespace}, tuple...)
	}
	name, err := json.Marshal(tuple)
	if err != nil {
		return "", fmt.Errorf("name %s lookup: %w", operation, err)
	}
	return string(name), nil
}

// NamedLookup retrieves the value of the lookup that LookupName named.
func (l *Lock) NamedLookup(name string) (string, bool, error) {
	var tuple []json.RawMessage
	if err := json.Unmarshal([]byte(name), &tuple); err != nil {
		return "", false, fmt.Errorf("lookup name %q: %w", name, err)
	}
	namespace := CoreLockNamespace
	if len(tuple) == 3 {
		if err := json.Unmarshal(tuple[0], &namespace); err != nil {
			return "", false, fmt.Errorf("lookup name %q: namespace: %w", name, err)
		}
		tuple = tuple[1:]
	}
	if len(tuple) != 2 {
		return "", false, fmt.Errorf("lookup name %q is not an operation and its inputs", name)
	}
	var operation string
	if err := json.Unmarshal(tuple[0], &operation); err != nil {
		return "", false, fmt.Errorf("lookup name %q: operation: %w", name, err)
	}
	// The numbers stay as they were written: a float64 can't hold them all.
	var inputs []any
	decoder := json.NewDecoder(bytes.NewReader(tuple[1]))
	decoder.UseNumber()
	if err := decoder.Decode(&inputs); err != nil {
		return "", false, fmt.Errorf("lookup name %q: inputs: %w", name, err)
	}
	value, ok := l.GetLookup(namespace, operation, inputs)
	return value, ok, nil
}

// PinnedWhenRead reports whether the lock had a value for a lookup in the core namespace
// before any was set in it: a later session finds that one, whichever it makes itself.
func (l *Lock) PinnedWhenRead(operation string, inputs []any) bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	read := l.read
	if read == nil {
		read = l.file
	}
	_, ok := read.Get(CoreLockNamespace, operation, normalizeLookupInputs(operation, inputs))
	return ok
}

// SetLookup sets the value for a generic lookup tuple.
func (l *Lock) SetLookup(namespace, operation string, inputs []any, value string) error {
	_, err := l.setLookup(namespace, operation, inputs, value, true)
	return err
}

// GetOrSetLookup is the value that the lock has for the lookup tuple, or value, set there, if
// it has none.
func (l *Lock) GetOrSetLookup(namespace, operation string, inputs []any, value string) (string, error) {
	return l.setLookup(namespace, operation, inputs, value, false)
}

func (l *Lock) setLookup(namespace, operation string, inputs []any, value string, replace bool) (string, error) {
	if l == nil {
		return "", fmt.Errorf("nil lock")
	}
	if value == "" {
		return "", fmt.Errorf("lookup value is required")
	}
	inputs = normalizeLookupInputs(operation, inputs)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return "", fmt.Errorf("nil lock")
	}
	if !replace {
		if had, ok := l.file.Get(namespace, operation, inputs); ok {
			return had, nil
		}
	}
	if l.read == nil {
		l.read = l.file.Clone()
	}
	return value, l.file.Set(namespace, operation, inputs, value)
}

func normalizeLookupInputs(operation string, inputs []any) []any {
	if operation != LockOperationGitLatest && operation != LockOperationGitSHA {
		return inputs
	}
	if len(inputs) == 0 {
		return inputs
	}
	remote, ok := inputs[0].(string)
	if !ok {
		return inputs
	}
	remote = NormalizeGitRemote(remote)
	if remote == "" {
		return inputs
	}
	normalized := append([]any(nil), inputs...)
	normalized[0] = remote
	return normalized
}

// Entries returns a deterministic snapshot of all lookup entries.
func (l *Lock) Entries() []LookupEntry {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.file == nil {
		return nil
	}

	rawEntries := l.file.Entries()
	entries := make([]LookupEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		entries = append(entries, LookupEntry{
			Namespace: entry.Namespace,
			Operation: entry.Operation,
			Inputs:    entry.Inputs,
			Value:     entry.Value,
		})
	}
	return entries
}
