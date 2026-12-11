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
	if _, ok := store.Authenticate("dev-sms-system-token"); ok {
		t.Fatal("development SMS system token must not exist outside dev mode")
	}
}

func TestLoadTokenStoreAddsSMSSystemPrincipalOnlyInDevMode(t *testing.T) {
	t.Setenv("MANDALA_TOKENS_JSON", "")
	t.Setenv("MANDALA_DEV_MODE", "true")
	t.Setenv("PROMETHEUS_BEARER_TOKEN", "")

	store, err := LoadTokenStoreFromEnv()
	if err != nil {
		t.Fatalf("LoadTokenStoreFromEnv in dev mode: %v", err)
	}
	principal, ok := store.Authenticate("dev-sms-system-token")
	if !ok || principal.Role != "system" || principal.Actor != "system:sms_harness" {
		t.Fatalf("unexpected SMS system principal: %+v, authenticated=%t", principal, ok)
	}

	t.Setenv("MANDALA_DEV_MODE", "false")
	store, err = LoadTokenStoreFromEnv()
	if err != nil {
		t.Fatalf("LoadTokenStoreFromEnv outside dev mode: %v", err)
	}
	if _, ok := store.Authenticate("dev-sms-system-token"); ok {
		t.Fatal("development SMS system token must not exist outside dev mode")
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
