package config

import (
	"os"
	"testing"
)

func unset(t *testing.T, name string) {
	t.Helper()
	// Setenv registers restoration of the original presence/value; unsetting
	// afterward lets this case distinguish absence from an explicit empty value.
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func TestCanonicalEnvironmentOverridesLegacyWithoutMutation(t *testing.T) {
	t.Setenv("DEVCTL_API", "https://legacy.example.test")
	unset(t, "DEVCTX_API")
	if got := Getenv("DEVCTX_API"); got != "https://legacy.example.test" {
		t.Fatal("legacy configuration was lost")
	}
	if _, present := os.LookupEnv("DEVCTX_API"); present {
		t.Fatal("lookup copied a legacy setting into the environment")
	}
	t.Setenv("DEVCTX_API", "https://current.example.test")
	for _, key := range []string{"DEVCTX_API", "DEVCTL_API"} {
		if got := Getenv(key); got != "https://current.example.test" {
			t.Fatal("canonical configuration did not win", key)
		}
	}
	t.Setenv("DEVCTX_API", "")
	if value, present := LookupEnv("DEVCTX_API"); !present || value != "" {
		t.Fatal("an explicitly empty new setting must suppress the legacy value")
	}
	if os.Getenv("DEVCTL_API") != "https://legacy.example.test" {
		t.Fatal("lookup mutated the original legacy setting")
	}
}

func TestUnrelatedEnvironmentKeepsNormalSemantics(t *testing.T) {
	t.Setenv("DEVCTX_CONFIG_TEST_OTHER", "value")
	t.Setenv("CONFIG_TEST_OTHER", "original")
	if value, present := LookupEnv("CONFIG_TEST_OTHER"); !present || value != "original" {
		t.Fatal("non-product setting was changed")
	}
	unset(t, "CONFIG_TEST_MISSING")
	if value, present := LookupEnv("CONFIG_TEST_MISSING"); present || value != "" {
		t.Fatal("absent non-product setting was fabricated")
	}
	unset(t, "DEVCTX_CONFIG_TEST_MISSING")
	unset(t, "DEVCTL_CONFIG_TEST_MISSING")
	if value, present := LookupEnv("DEVCTX_CONFIG_TEST_MISSING"); present || value != "" {
		t.Fatal("absent product setting was fabricated")
	}
}
