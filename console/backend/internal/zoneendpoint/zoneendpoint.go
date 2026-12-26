// Package zoneendpoint validates where a Proxmox zone may send credentials.
package zoneendpoint

import (
	"errors"
	"fmt"

	"github.com/slchris/qubes-air/console/internal/hostallowlist"
	"github.com/slchris/qubes-air/console/internal/providerhttp"
)

// ConfigKey and EnvKey name the allowlist in operator-facing errors.
const (
	ConfigKey = "orchestrator.proxmox_allowed_hosts"
	EnvKey    = "QUBES_AIR_PROXMOX_ALLOWED_HOSTS"
)

// ErrHostNotAllowed reports an endpoint whose host is absent from the allowlist.
var ErrHostNotAllowed = errors.New("proxmox endpoint host is not in the allowlist")

// Validate checks that endpoint is an HTTPS URL with no credentials, query or
// fragment and that its host is covered by allowed. A nil allowlist permits
// nothing.
func Validate(endpoint string, allowed *hostallowlist.Allowlist) error {
	host, err := providerhttp.ParseEndpoint(endpoint)
	if err != nil {
		return err
	}
	if allowed == nil || !allowed.AllowsHost(host) {
		return fmt.Errorf("%w: host %q is not listed in %s; add %q to %s (or %s) to permit this Proxmox host",
			ErrHostNotAllowed, host, ConfigKey, host, ConfigKey, EnvKey)
	}
	return nil
}
