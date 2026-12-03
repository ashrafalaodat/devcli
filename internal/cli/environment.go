package cli

import (
	"os"
	"path/filepath"
	"strings"

	envconfig "devctx.local/devctx/internal/config"
)

// Old generated exec kubeconfigs pin six legacy settings in their child
// environment. Honor that complete tuple only for an actual legacy-named
// credential invocation from kubectl, so inherited canonical shell settings
// cannot silently switch the file's identity/profile. Ordinary commands retain
// canonical precedence, and no process-global environment is modified.
func commandEnvironment(argv0, command string, explicitAPI bool) func(string) string {
	validExec, _ := kubernetesExecInfo()
	if strings.TrimSuffix(strings.ToLower(filepath.Base(argv0)), ".exe") != "devctl" || command != "credential" || !explicitAPI || !validExec {
		return envconfig.Getenv
	}
	legacy := map[string]string{}
	for _, suffix := range []string{"CONFIG_DIR", "OIDC_CONFIG", "ISSUER", "DEV_HTTP", "DEV_TOKEN_FILE", "API_CA_FILE"} {
		value, present := os.LookupEnv("DEVCTL_" + suffix)
		if !present {
			return envconfig.Getenv
		}
		legacy["DEVCTX_"+suffix] = value
	}
	return func(key string) string {
		if value, ok := legacy[key]; ok {
			return value
		}
		return envconfig.Getenv(key)
	}
}
