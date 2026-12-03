// Package config keeps environment configuration compatible across the product
// rename without copying settings or credentials into process-global state.
package config

import (
	"os"
	"strings"
)

// LookupEnv prefers an explicitly present DEVCTX_ setting, including an empty
// value, then falls back to the corresponding legacy DEVCTL_ setting. Other
// environment names retain normal os.LookupEnv behavior.
func LookupEnv(key string) (string, bool) {
	if strings.HasPrefix(key, "DEVCTL_") {
		key = "DEVCTX_" + strings.TrimPrefix(key, "DEVCTL_")
	}
	if !strings.HasPrefix(key, "DEVCTX_") {
		return os.LookupEnv(key)
	}
	if value, present := os.LookupEnv(key); present {
		return value, true
	}
	return os.LookupEnv("DEVCTL_" + strings.TrimPrefix(key, "DEVCTX_"))
}

func Getenv(key string) string {
	value, _ := LookupEnv(key)
	return value
}
