package zoneendpoint

import (
	"testing"

	"github.com/slchris/qubes-air/console/internal/hostallowlist"
	"github.com/stretchr/testify/require"
)

func TestValidateAcceptsAllowedHosts(t *testing.T) {
	allowed, err := hostallowlist.New([]string{"pve.example.test", "pve_1.lan", "192.168.1.10", "10.31.0.0/24"})
	require.NoError(t, err)
	for _, endpoint := range []string{
		"https://pve.example.test:8006",
		"https://pve_1.lan:8006",
		"https://PVE.EXAMPLE.TEST/",
		"https://192.168.1.10:8006/",
		"https://10.31.0.200:8006",
	} {
		require.NoError(t, Validate(endpoint, allowed), endpoint)
	}
}

func TestValidateRejectsDisallowedHostWithActionableError(t *testing.T) {
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)
	err = Validate("https://attacker.example:8006", allowed)
	require.ErrorIs(t, err, ErrHostNotAllowed)
	require.Contains(t, err.Error(), ConfigKey)
	require.Contains(t, err.Error(), `"attacker.example"`)
}

func TestValidateEmptyAllowlistDeniesAll(t *testing.T) {
	allowed, err := hostallowlist.New(nil)
	require.NoError(t, err)
	require.ErrorIs(t, Validate("https://192.168.1.10:8006", allowed), ErrHostNotAllowed)
	require.ErrorIs(t, Validate("https://pve.example.test:8006", nil), ErrHostNotAllowed)
}

func TestValidateRejectsUnsafeURLs(t *testing.T) {
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)
	for name, endpoint := range map[string]string{
		"plain http": "http://pve.example.test:8006",
		"userinfo":   "https://user:pass@pve.example.test:8006",
		"query":      "https://pve.example.test:8006/?x=1",
		"fragment":   "https://pve.example.test:8006/#x",
		"empty":      "",
		"missing":    "https://",
	} {
		t.Run(name, func(t *testing.T) {
			err := Validate(endpoint, allowed)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrHostNotAllowed)
		})
	}
}
