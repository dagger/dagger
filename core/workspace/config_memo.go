package workspace

import (
	"crypto/sha256"
	"reflect"
	"sync"
)

// parsedConfigLimit is how many parsed configs ParseConfigAt keeps: a
// workspace's own, the ones it includes, and the few other contents a session
// reads.
const parsedConfigLimit = 16

// parsedConfigs is what ParseConfigAt keeps of the configs it parsed.
var parsedConfigs = newParsedConfigMemo(parsedConfigLimit)

// parsedConfig is what ParseConfigAt makes of one dagger.toml in one
// directory.
type parsedConfig struct {
	// cfg is parsed and reconciled. It is never handed out: callers change
	// what they get, so each gets a copy.
	cfg *Config
	// warnings are what CheckConfigFields reports, messages what reconciling
	// the SDK scopes reports. Each call logs them as parsing logged them.
	warnings, messages []string
}

type parsedConfigKey struct {
	sum [sha256.Size]byte
	dir string
}

type parsedConfigEntry struct {
	once   sync.Once
	parsed *parsedConfig
	err    error
}

// parsedConfigMemo parses a dagger.toml once per content and directory, however
// many callers ask at once, and forgets the oldest of what it holds past its
// limit. It keeps no error. An entry forgotten while its parse is still
// running does not stop that parse, and a later call for the same content
// parses it again.
type parsedConfigMemo struct {
	mu      sync.Mutex
	limit   int
	entries map[parsedConfigKey]*parsedConfigEntry
	// order lists the keys of entries, oldest first.
	order []parsedConfigKey
}

func newParsedConfigMemo(limit int) *parsedConfigMemo {
	return &parsedConfigMemo{limit: limit, entries: map[parsedConfigKey]*parsedConfigEntry{}}
}

// get returns what parse makes of the config data in dir, running it only if
// no call has for the same data and dir. When parse fails, the error and
// whatever it returned with it go to every call waiting on it, and the next
// call parses again.
func (m *parsedConfigMemo) get(data []byte, dir string, parse func() (*parsedConfig, error)) (*parsedConfig, error) {
	key := parsedConfigKey{sum: sha256.Sum256(data), dir: dir}
	m.mu.Lock()
	entry, ok := m.entries[key]
	if !ok {
		entry = &parsedConfigEntry{}
		m.entries[key] = entry
		m.order = append(m.order, key)
		for len(m.order) > m.limit {
			delete(m.entries, m.order[0])
			m.order = m.order[1:]
		}
	}
	m.mu.Unlock()

	entry.once.Do(func() { entry.parsed, entry.err = parse() })
	if entry.err != nil {
		m.mu.Lock()
		if m.entries[key] == entry {
			delete(m.entries, key)
			for i, k := range m.order {
				if k == key {
					m.order = append(m.order[:i], m.order[i+1:]...)
					break
				}
			}
		}
		m.mu.Unlock()
	}
	return entry.parsed, entry.err
}

// copyConfig returns a copy of cfg that shares no map, slice or pointer with
// it, down to the values of the modules' and SDKs' settings. A nil map or
// slice stays nil and an empty one stays empty, as callers may tell them apart.
func copyConfig(cfg *Config) *Config {
	if cfg == nil {
		return nil
	}
	return copyValue(reflect.ValueOf(cfg)).Interface().(*Config)
}

func copyValue(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		c := reflect.New(v.Type().Elem())
		c.Elem().Set(copyValue(v.Elem()))
		return c
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		c := reflect.New(v.Type()).Elem()
		c.Set(copyValue(v.Elem()))
		return c
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		c := reflect.MakeMapWithSize(v.Type(), v.Len())
		for iter := v.MapRange(); iter.Next(); {
			c.SetMapIndex(iter.Key(), copyValue(iter.Value()))
		}
		return c
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		if scalarKind(v.Type().Elem().Kind()) {
			reflect.Copy(c, v)
			return c
		}
		for i := range v.Len() {
			c.Index(i).Set(copyValue(v.Index(i)))
		}
		return c
	case reflect.Array:
		c := reflect.New(v.Type()).Elem()
		for i := range v.Len() {
			c.Index(i).Set(copyValue(v.Index(i)))
		}
		return c
	case reflect.Struct:
		// Unexported fields, which only a copy of the whole struct reaches,
		// stay shared: the config's own types have none, and a value that
		// has is one of toml's, such as a time.
		c := reflect.New(v.Type()).Elem()
		c.Set(v)
		for i := range v.NumField() {
			if f := c.Field(i); f.CanSet() {
				f.Set(copyValue(v.Field(i)))
			}
		}
		return c
	default:
		return v
	}
}

func scalarKind(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}
