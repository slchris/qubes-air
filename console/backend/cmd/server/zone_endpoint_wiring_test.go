package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/slchris/qubes-air/console/internal/config"
	"github.com/slchris/qubes-air/console/internal/hostallowlist"
	"github.com/slchris/qubes-air/console/internal/models"
	"github.com/slchris/qubes-air/console/internal/provider"
	"github.com/slchris/qubes-air/console/internal/service"
	"github.com/slchris/qubes-air/console/internal/zoneendpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func storedProxmoxZone(t *testing.T, store credentialStore, id, endpoint string) *models.Zone {
	t.Helper()
	now := time.Now()
	zone := &models.Zone{
		ID: id, Name: id, Type: models.ZoneTypeProxmox, Status: models.ZoneStatusDisconnected,
		Config: models.ZoneConfig{
			Endpoint: endpoint,
			Proxmox:  &models.ProxmoxZoneConfig{CredentialID: store.operatorID},
		},
		CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, store.zones.Create(context.Background(), zone))
	return zone
}

// TestProxmoxAdapterAndSchedulerShareEndpointCheck — the provider adapter and
// the capacity scheduler must both refuse a stored zone whose endpoint is not
// in the configured allowlist, before any credential can be sent. Both are
// wired with the same resolver/allowlist by production code.
func TestProxmoxAdapterAndSchedulerShareEndpointCheck(t *testing.T) {
	store := newCredentialStore(t)
	zone := storedProxmoxZone(t, store, "old-zone", "https://attacker.example:8006")
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	registry := provider.NewRegistry()
	require.NoError(t, registerProxmoxAdapter(registry, store.zones, store.repo, nil,
		config.OrchestratorConfig{}, allowed))
	_, err = registry.For(context.Background(), zone)
	require.Error(t, err)
	require.ErrorIs(t, err, zoneendpoint.ErrHostNotAllowed)
	assert.Contains(t, err.Error(), zoneendpoint.ConfigKey)

	scheduler := service.NewClusterScheduler(store.zones,
		service.NewZoneCredentialResolver(store.zones, store.repo, allowed))
	_, err = scheduler.Capacity(context.Background(), zone.ID)
	require.Error(t, err)
	require.ErrorIs(t, err, zoneendpoint.ErrHostNotAllowed)
	assert.Contains(t, err.Error(), zoneendpoint.ConfigKey)
}

func TestWarnUnlistedZoneEndpointsNamesOnlyRefusedZones(t *testing.T) {
	store := newCredentialStore(t)
	storedProxmoxZone(t, store, "zone-allowed", "https://pve.example.test:8006")
	storedProxmoxZone(t, store, "zone-refused", "https://attacker.example:8006")
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	assert.Contains(t, out, "zone-refused")
	assert.Contains(t, out, "attacker.example")
	assert.NotContains(t, out, "zone-allowed")
}

func TestWarnUnlistedZoneEndpointsDoesNotBlameListForListedHost(t *testing.T) {
	store := newCredentialStore(t)
	storedProxmoxZone(t, store, "zone-probe", "http://pve.example.test:8006")
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	assert.Contains(t, out, "zone-probe")
	assert.NotContains(t, out, "endpoint pve.example.test:8006 is not permitted by "+zoneendpoint.ConfigKey)
	assert.NotContains(t, out, "is not permitted by "+zoneendpoint.ConfigKey)
}

func TestWarnUnlistedZoneEndpointsChecksBeyondFirstPage(t *testing.T) {
	store := newCredentialStore(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("zone-allowed-%03d", i)
		at := base.Add(time.Duration(i) * time.Minute)
		zone := &models.Zone{
			ID: id, Name: id, Type: models.ZoneTypeProxmox, Status: models.ZoneStatusDisconnected,
			Config: models.ZoneConfig{
				Endpoint: "https://pve.example.test:8006",
				Proxmox:  &models.ProxmoxZoneConfig{CredentialID: store.operatorID},
			},
			CreatedAt: at, UpdatedAt: at,
		}
		require.NoError(t, store.zones.Create(context.Background(), zone))
	}
	refusedAt := base.Add(-time.Minute)
	refused := &models.Zone{
		ID: "zone-refused", Name: "zone-refused", Type: models.ZoneTypeProxmox,
		Status: models.ZoneStatusDisconnected,
		Config: models.ZoneConfig{
			Endpoint: "https://attacker.example:8006",
			Proxmox:  &models.ProxmoxZoneConfig{CredentialID: store.operatorID},
		},
		CreatedAt: refusedAt, UpdatedAt: refusedAt,
	}
	require.NoError(t, store.zones.Create(context.Background(), refused))
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	assert.Contains(t, out, "zone-refused")
	assert.Contains(t, out, "attacker.example")
}

func TestWarnUnlistedZoneEndpointsRedactsEndpointCredentials(t *testing.T) {
	store := newCredentialStore(t)
	storedProxmoxZone(t, store, "zone-refused", "https://admin:supersecret@attacker.example:8006/path")
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	assert.Contains(t, out, "zone-refused")
	assert.NotContains(t, out, "attacker.example")
	assert.NotContains(t, out, "supersecret")
	assert.NotContains(t, out, "admin")
	assert.NotContains(t, out, "/path")
}

func TestWarnUnlistedZoneEndpointsLogsOnlyNameWhenPasswordHasDelimiters(t *testing.T) {
	store := newCredentialStore(t)
	storedProxmoxZone(t, store, "zone-hash", "https://root:73519#x@pve:8006")
	storedProxmoxZone(t, store, "zone-slash", "https://root:73519/x@pve:8006")
	storedProxmoxZone(t, store, "zone-question", "https://root:73519?x@pve:8006")
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	for _, id := range []string{"zone-hash", "zone-slash", "zone-question"} {
		assert.Contains(t, out, id)
	}
	for _, secret := range []string{"73519", "root", "x@pve"} {
		assert.NotContains(t, out, secret)
	}
}

func TestWarnUnlistedZoneEndpointsLogsOnlyNameWhenEndpointUnparseable(t *testing.T) {
	store := newCredentialStore(t)
	storedProxmoxZone(t, store, "zone-malformed", "https://admin:supersecret@bad host")
	allowed, err := hostallowlist.New([]string{"pve.example.test"})
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	assert.Contains(t, out, "zone-malformed")
	assert.NotContains(t, out, "supersecret")
	assert.NotContains(t, out, "admin")
}

func TestWarnUnlistedZoneEndpointsNamesConfigKeyWhenEmpty(t *testing.T) {
	store := newCredentialStore(t)
	storedProxmoxZone(t, store, "zone-legacy", "https://192.168.1.10:8006")
	allowed, err := hostallowlist.New(nil)
	require.NoError(t, err)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	warnUnlistedZoneEndpoints(store.zones, allowed)

	out := buf.String()
	assert.Contains(t, out, "zone-legacy")
	assert.True(t, strings.Contains(out, zoneendpoint.ConfigKey), out)
}
