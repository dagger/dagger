package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDNSStrictOrder(t *testing.T) {
	for _, tc := range []struct {
		json string
		want bool
	}{
		{`{}`, true},
		{`{"dns": {}}`, true},
		{`{"dns": {"strictOrder": true}}`, true},
		{`{"dns": {"strictOrder": false}}`, false},
	} {
		var cfg Config
		require.NoError(t, json.Unmarshal([]byte(tc.json), &cfg))
		require.Equal(t, tc.want, cfg.DNSStrictOrder(), tc.json)
	}
}
