package dagql

import (
	"encoding/json"
	"testing"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// A part's value is on the wire what an engine makes of it again. The service, which sees
// only its kind and its services, can give the services other numbers.
func TestAPartValueIsReadAsItWasWritten(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]SnapshotValue{
		"a kind alone": {Kind: "snapshot"},
		"a platform":   {Kind: "file", Path: "/a/b", Platform: &ocispecs.Platform{OS: "linux", Architecture: "arm64", OSVersion: "6.1", OSFeatures: []string{"a", "b"}, Variant: "v8"}},
		"services, one of them bound twice": {Kind: "directory", Path: "/", Services: []TransferredServiceBinding{
			{ServiceResultID: 7, Hostname: "db", Aliases: []string{"x", "y"}},
			{ServiceResultID: 5, Hostname: "web"},
			{ServiceResultID: 7, Hostname: "db2", Aliases: []string{"z"}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(WirePartValue(value))
			require.NoError(t, err)
			var wire protocol.PartValue
			require.NoError(t, json.Unmarshal(raw, &wire))
			require.Equal(t, value.Kind, wire.Kind)
			var services []uint64
			for i, service := range value.Services {
				services = append(services, service.ServiceResultID)
				wire.Services[i] += 100
				value.Services[i].ServiceResultID += 100
			}
			got, err := snapshotValueOf(wire)
			require.NoError(t, err)
			require.Equal(t, value, got)
			require.Len(t, wire.Services, len(services))
			require.NotContains(t, string(wire.Record), "107", "the record has no numbers of the services")
			require.NotContains(t, string(wire.Record), "7,")
		})
	}
}

func TestAPartValueThatCannotBeReadIsRefused(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ record, err string }{
		"no record":                   {"", "part value's record"},
		"no JSON":                     {`{"path":`, "part value's record"},
		"another record":              {`{"path":{"a":1}}`, "part value's record"},
		"a service at no place":       {`{"services":[{"hostname":"db"}]}`, "names service 0 of 1"},
		"a service at a negative one": {`{"services":[{"service":-1}]}`, "names service -1 of 1"},
		"a service that isn't there":  {`{"services":[{"service":2}]}`, "names service 2 of 1"},
		"a service too many":          {`{"services":[{"service":1},{"service":1}]}`, "names 2 services, and the value has 1"},
		"no service":                  {`{}`, "names 0 services, and the value has 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := snapshotValueOf(protocol.PartValue{Kind: "directory", Services: []uint64{7}, Record: json.RawMessage(test.record)})
			require.ErrorContains(t, err, test.err)
		})
	}
}

// A value that its sender gave no record is refused as it arrives, not read as one whose
// record says nothing.
func TestAPartValueSentWithoutARecordIsRefused(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(protocol.PartValue{Kind: "file"})
	require.NoError(t, err)
	for _, sent := range []string{string(raw), `{"kind":"file"}`, `{"kind":"file","record":null}`} {
		var value protocol.PartValue
		require.NoError(t, json.Unmarshal([]byte(sent), &value))
		_, err := snapshotValueOf(value)
		require.ErrorContains(t, err, "part value's record", sent)
	}
}

// Two values of a bundle can have the same record and other services.
func TestPartValuesOfOneRecordHaveTheirOwnServices(t *testing.T) {
	t.Parallel()
	records := partValueRecords{}
	wire := WirePartValue(SnapshotValue{Kind: "directory", Path: "/a", Services: []TransferredServiceBinding{{ServiceResultID: 1, Hostname: "db"}}})
	first, err := records.snapshotValue(wire)
	require.NoError(t, err)
	wire.Services = []uint64{2}
	second, err := records.snapshotValue(wire)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, uint64(1), first.Services[0].ServiceResultID)
	require.Equal(t, uint64(2), second.Services[0].ServiceResultID)
	require.Equal(t, "/a", second.Path)
}
