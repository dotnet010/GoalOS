package config_test

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/goalos/goalos/internal/config"
)

func TestWriteDefaultRoundTripMatchesDefault(t *testing.T) {
	for _, key := range []string{
		"GOALOS_PORT",
		"GOALOS_AUTONOMY",
		"GOALOS_PERSONA",
		"GOALOS_LLM_PROVIDER",
		"GOALOS_LLM_MODEL",
		"GOALOS_LLM_BASE_URL",
		"OLLAMA_BASE_URL",
		"OLLAMA_MODEL",
		"GOALOS_LLM_TEMPERATURE",
	} {
		t.Setenv(key, "")
	}

	path := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := config.WriteDefault(path); err != nil {
		t.Fatalf("WriteDefault: %v", err)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load generated config: %v", err)
	}
	want := config.Default()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip config differs:\ngot:  %#v\nwant: %#v", got, want)
	}

	// Keep the product values independent from Default so changing both the
	// writer and Default cannot silently redefine the planning budget contract.
	if got.LLM.MaxTokens != 16384 {
		t.Fatalf("product default max_tokens changed: got %d, want 16384", got.LLM.MaxTokens)
	}
	if got.LLM.PlanTimeout != 600*time.Second {
		t.Fatalf("product default plan_timeout changed: got %s, want 600s", got.LLM.PlanTimeout)
	}
}
