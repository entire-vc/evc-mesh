package config

import "testing"

func TestSharedResultFlagsDefaultAndExplicitOptIn(t *testing.T) {
	for _, value := range []string{"", "false", "true", "invalid"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("MESH_SHARED_RESULT_CAPABILITY_ENABLED", value)
			t.Setenv("MESH_SHARED_RESULT_EXPOSURE_ENABLED", value)
			cfg := Load().SharedResult
			want := value == "true"
			if cfg.CapabilityEnabled != want || cfg.ExposureEnabled != want {
				t.Fatalf("shared result requires explicit valid opt-in: got %+v", cfg)
			}
		})
	}
}
