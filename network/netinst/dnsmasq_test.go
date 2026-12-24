package netinst

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteDnsmasqConfigStrictOrder(t *testing.T) {
	for _, tc := range []struct {
		strictOrder bool
		contains    bool
	}{
		{strictOrder: true, contains: true},
		{strictOrder: false, contains: false},
	} {
		path := filepath.Join(t.TempDir(), "dnsmasq.conf")
		require.NoError(t, writeDnsmasqConfig(path, dnsmasqConfig{
			Domain:             "dagger.local",
			NetworkInterface:   "dagger0",
			PidFile:            "/run/dnsmasq.pid",
			AddnHostsFile:      "/hosts",
			UpstreamResolvFile: "/resolv.conf",
			StrictOrder:        tc.strictOrder,
		}))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		conf := string(data)
		if tc.contains {
			require.Contains(t, conf, "\nstrict-order\nlocal=/dagger.local/\n")
		} else {
			require.NotContains(t, conf, "strict-order")
			require.Contains(t, conf, "REPLACED.\nlocal=/dagger.local/\n")
		}
	}
}
