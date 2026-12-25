module github.com/slchris/qubes-air/console

go 1.26.10

// The go 1.26.12 patch fixes reachable standard-library advisories. Local go
// commands auto-switch to it when GOTOOLCHAIN is unset; CI pins GO_VERSION to
// 1.26.12 because actions/setup-go sets GOTOOLCHAIN=local.
toolchain go1.26.12

require (
	github.com/gin-gonic/gin v1.9.1
	github.com/google/uuid v1.6.0
	github.com/mattn/go-sqlite3 v1.14.52
	github.com/stretchr/testify v1.11.1
	// GO-2026-5932 flags this whole module because x/crypto/openpgp is
	// unmaintained and has no fixed version. This module imports ssh and
	// scrypt only, and govulncheck does not treat the advisory as reachable.
	golang.org/x/crypto v0.60.0
	// Pinned to the dev pseudo-version because it is the only release that fixes
	// GO-2026-6443 (server panic via missing authority/Host headers), which is
	// reachable from internal/transport/grpc/server.go Serve. Move to the tagged
	// release once v1.85.0 lands.
	google.golang.org/grpc v1.85.0-dev.0.20260825072537-93e31b48545e
	google.golang.org/protobuf v1.36.12
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/bytedance/sonic v1.9.1 // indirect
	github.com/chenzhuoyu/base64x v0.0.0-20221115062448-fe3a3abad311 // indirect
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/gabriel-vasile/mimetype v1.4.2 // indirect
	github.com/gin-contrib/sse v0.1.0 // indirect
	github.com/go-playground/locales v0.14.1 // indirect
	github.com/go-playground/universal-translator v0.18.1 // indirect
	github.com/go-playground/validator/v10 v10.14.0 // indirect
	github.com/goccy/go-json v0.10.2 // indirect
	github.com/json-iterator/go v1.1.12 // indirect
	github.com/klauspost/cpuid/v2 v2.2.4 // indirect
	github.com/leodido/go-urn v1.2.4 // indirect
	github.com/mattn/go-isatty v0.0.19 // indirect
	github.com/modern-go/concurrent v0.0.0-20180306012644-bacd9c7ef1dd // indirect
	github.com/modern-go/reflect2 v1.0.2 // indirect
	github.com/pelletier/go-toml/v2 v2.1.0 // indirect
	github.com/pmezard/go-difflib v1.0.1-0.20181226105442-5d4384ee4fb2 // indirect
	github.com/twitchyliquid64/golang-asm v0.15.1 // indirect
	github.com/ugorji/go/codec v1.2.11 // indirect
	golang.org/x/arch v0.3.0 // indirect
	// v0.64.0 is the fix line for CVE-2026-78669 and the other x/net
	// advisories reported against v0.60.0.
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260817212433-ac3dfec99bb1 // indirect
)
