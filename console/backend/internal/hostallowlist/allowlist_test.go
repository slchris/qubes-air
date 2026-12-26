package hostallowlist

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewValidEntries(t *testing.T) {
	list, err := New([]string{
		"pve.example.test",
		"PVE2.example.test",
		"pve1",
		"pve_1.lan",
		"192.168.1.10",
		"192.168.2.0/24",
		"fd00:1234::/64",
		"2001:db8::1",
	})
	require.NoError(t, err)
	for _, host := range []string{
		"pve.example.test",
		"pve2.example.test",
		"pve1",
		"pve_1.lan",
		"192.168.1.10",
		"192.168.2.42",
		"fd00:1234::5",
		"2001:db8::1",
	} {
		require.True(t, list.AllowsHost(host), host)
	}
	for _, host := range []string{
		"other.example.test",
		"192.168.1.11",
		"192.168.3.1",
		"pve.example.test.evil",
		"fd00:9999::1",
	} {
		require.False(t, list.AllowsHost(host), host)
	}
}

func TestNewRejectsInvalidEntries(t *testing.T) {
	for name, entries := range map[string][]string{
		"empty":       {""},
		"wildcard":    {"*.example.test"},
		"scheme":      {"https://pve.example.test"},
		"port":        {"pve.example.test:8006"},
		"path":        {"pve.example.test/api"},
		"bad network": {"192.168.1.0/99"},
		"bad label":   {"-pve.example.test"},
		"duplicate":   {"pve.example.test", "PVE.EXAMPLE.TEST"},
		"empty label": {"pve..example.test"},
		"too long":    {string(make([]byte, 254))},
		"non-ascii":   {"pvé.example.test"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(entries)
			require.Error(t, err, entries)
		})
	}
}

func TestAllowlistEmptyAndNilDenyEverything(t *testing.T) {
	empty, err := New(nil)
	require.NoError(t, err)
	require.False(t, empty.AllowsHost("pve.example.test"))
	require.False(t, empty.AllowsHost("192.168.1.10"))

	var nilList *Allowlist
	require.False(t, nilList.AllowsHost("pve.example.test"))
}

func TestNetworkDoesNotMatchHostname(t *testing.T) {
	list, err := New([]string{"192.168.2.0/24"})
	require.NoError(t, err)
	require.True(t, list.AllowsHost("192.168.2.42"))
	require.False(t, list.AllowsHost("pve.example.test"),
		"a CIDR must not match a hostname, even if that name resolves into the range")
}

func TestMappedIPv4IsNormalized(t *testing.T) {
	list, err := New([]string{"192.168.1.10", "2001:db8::/32"})
	require.NoError(t, err)
	require.True(t, list.AllowsHost("::ffff:192.168.1.10"))
	require.False(t, list.AllowsHost("::ffff:192.168.1.11"))
	require.False(t, list.AllowsHost("192.168.1.11"))
}

func TestNewRejectsMistypedIP(t *testing.T) {
	if _, err := New([]string{"192.168.1.300"}); err == nil {
		t.Error("192.168.1.300 was accepted as a hostname")
	}
}

func TestAllowlistAcceptsUnderscoreHostname(t *testing.T) {
	list, err := New([]string{"pve_1.lan"})
	require.NoError(t, err)
	require.True(t, list.AllowsHost("pve_1.lan"))
	require.True(t, ValidHostname("pve_1.lan"))
}
