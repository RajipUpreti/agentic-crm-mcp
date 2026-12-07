package seed

import (
	"testing"
)

func TestLoadTokenStoreAddsDedicatedMetricsPrincipal(t *testing.T) {
	t.Setenv("MANDALA_TOKENS_JSON", `{}`)
	t.Setenv("MANDALA_DEV_MODE", "false")
	t.Setenv("PROMETHEUS_BEARER_TOKEN", "metrics-test-token")

	store, err := LoadTokenStoreFromEnv()
	if err != nil {
		t.Fatalf("LoadTokenStoreFromEnv: %v", err)
	}
	principal, ok := store.Authenticate("metrics-test-token")
	if !ok || principal.Role != "metrics" || principal.Actor != "system:prometheus" {
		t.Fatalf("unexpected metrics principal: %+v, authenticated=%t", principal, ok)
	}
}

func TestLoadTokenStoreRejectsMetricsTokenCollision(t *testing.T) {
	t.Setenv("MANDALA_TOKENS_JSON", `{"metrics-test-token":{"FirmID":"01930000-0000-7000-8000-000000000001","Actor":"staff:test","Role":"staff"}}`)
	t.Setenv("MANDALA_DEV_MODE", "false")
	t.Setenv("PROMETHEUS_BEARER_TOKEN", "metrics-test-token")

	if _, err := LoadTokenStoreFromEnv(); err == nil {
		t.Fatal("expected conflicting metrics token to be rejected")
	}
}

func TestLoadTokenStoreRejectsDevMetricsTokenOutsideDevMode(t *testing.T) {
	t.Setenv("MANDALA_TOKENS_JSON", "")
	t.Setenv("MANDALA_DEV_MODE", "false")
	t.Setenv("PROMETHEUS_BEARER_TOKEN", "dev-prometheus-token")

	if _, err := LoadTokenStoreFromEnv(); err == nil {
		t.Fatal("expected the default development token to be rejected outside dev mode")
	}
}
