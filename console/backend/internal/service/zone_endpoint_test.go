package service

import (
	"context"
	"strings"
	"testing"

	"github.com/slchris/qubes-air/console/internal/hostallowlist"
	"github.com/slchris/qubes-air/console/internal/models"
	"github.com/slchris/qubes-air/console/internal/scheduler"
	"github.com/slchris/qubes-air/console/internal/zoneendpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestZoneService_ProxmoxEndpointAllowlist(t *testing.T) {
	ctx := context.Background()
	allowed, err := hostallowlist.New([]string{"pve.example.test", "192.168.1.10", "10.31.0.0/24"})
	require.NoError(t, err)
	svc, _, cleanup := setupZoneServiceWithOptions(t, proxmoxOnlyAdapters(t),
		WithProxmoxAllowedHosts(allowed))
	defer cleanup()

	create := func(endpoint string) (*models.Zone, error) {
		return svc.Create(ctx, &models.ZoneCreateRequest{
			Name: "pve", Type: models.ZoneTypeProxmox,
			Config: models.ZoneConfig{Endpoint: endpoint},
		})
	}
	for _, endpoint := range []string{
		"https://pve.example.test:8006",
		"https://192.168.1.10:8006",
		"https://10.31.0.200:8006",
	} {
		_, err := create(endpoint)
		require.NoError(t, err, endpoint)
	}

	for name, endpoint := range map[string]string{
		"plain http":    "http://pve.example.test:8006",
		"userinfo":      "https://user:pass@pve.example.test:8006",
		"query":         "https://pve.example.test:8006/?x=1",
		"fragment":      "https://pve.example.test:8006/#x",
		"empty":         "",
		"unlisted":      "https://attacker.example:8006",
		"unlisted CIDR": "https://192.168.2.10:8006",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := create(endpoint)
			require.ErrorIs(t, err, ErrInvalidZoneConfig)
		})
	}

	_, err = create("https://attacker.example:8006")
	require.ErrorIs(t, err, ErrInvalidZoneConfig)
	require.ErrorIs(t, err, zoneendpoint.ErrHostNotAllowed)
	assert.Contains(t, err.Error(), zoneendpoint.ConfigKey)
	assert.Contains(t, err.Error(), `"attacker.example"`)

	zone, err := create("https://pve.example.test:8006")
	require.NoError(t, err)
	bad := zone.Config
	bad.Endpoint = "https://attacker.example:8006"
	_, err = svc.Update(ctx, zone.ID, &models.ZoneUpdateRequest{Config: &bad})
	require.ErrorIs(t, err, ErrInvalidZoneConfig)
	stored, err := svc.GetByID(ctx, zone.ID)
	require.NoError(t, err)
	assert.Equal(t, "https://pve.example.test:8006", stored.Config.Endpoint,
		"a refused update must not persist")

	good := zone.Config
	good.Endpoint = "https://192.168.1.10:8006"
	updated, err := svc.Update(ctx, zone.ID, &models.ZoneUpdateRequest{Config: &good})
	require.NoError(t, err)
	assert.Equal(t, "https://192.168.1.10:8006", updated.Config.Endpoint)
}

func TestZoneService_EmptyAllowlistRefusesProxmoxEndpoint(t *testing.T) {
	svc, _, cleanup := setupZoneServiceWithOptions(t, proxmoxOnlyAdapters(t),
		WithProxmoxAllowedHosts(nil))
	defer cleanup()
	_, err := svc.Create(context.Background(), &models.ZoneCreateRequest{
		Name: "pve", Type: models.ZoneTypeProxmox,
		Config: models.ZoneConfig{Endpoint: "https://192.168.1.10:8006"},
	})
	require.ErrorIs(t, err, ErrInvalidZoneConfig)
	assert.Contains(t, err.Error(), zoneendpoint.ConfigKey)
	assert.Contains(t, err.Error(), `"192.168.1.10"`)
}

type recordingSecretReader struct {
	calls  int
	secret string
}

func (r *recordingSecretReader) GetSecret(context.Context, string) (string, error) {
	r.calls++
	return r.secret, nil
}

func TestZoneCredentialResolverChecksEndpointBeforeReadingSecret(t *testing.T) {
	ctx := context.Background()
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	zoneWith := func(endpoint string) *models.Zone {
		return &models.Zone{
			ID: "z1", Name: "pve", Type: models.ZoneTypeProxmox,
			Config: models.ZoneConfig{
				Endpoint: endpoint,
				Proxmox:  &models.ProxmoxZoneConfig{CredentialID: "cred-1"},
			},
		}
	}

	for name, tc := range map[string]struct {
		endpoint  string
		allowed   *hostallowlist.Allowlist
		wantErr   error
		wantReads int
	}{
		"disallowed host": {"https://attacker.example:8006", allowed, zoneendpoint.ErrHostNotAllowed, 0},
		"plain http":      {"http://pve.example.test:8006", allowed, nil, 0},
		"empty allowlist": {"https://pve.example.test:8006", nil, zoneendpoint.ErrHostNotAllowed, 0},
		"allowed":         {"https://pve.example.test:8006", allowed, nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			reader := &recordingSecretReader{secret: "root@pam!tok=secret-value"}
			resolve := NewZoneCredentialResolver(&stubZoneRepo{zone: zoneWith(tc.endpoint)}, reader, tc.allowed)
			creds, err := resolve(ctx, "z1")
			assert.Equal(t, tc.wantReads, reader.calls, "secret reads")
			if tc.endpoint == "https://pve.example.test:8006" && tc.allowed == allowed {
				require.NoError(t, err)
				assert.Equal(t, scheduler.Credentials{
					Endpoint: tc.endpoint, APIToken: "root@pam!tok=secret-value",
				}, creds)
				return
			}
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			assert.False(t, strings.Contains(err.Error(), "secret-value"), "refusal must not carry the secret")
		})
	}
}
