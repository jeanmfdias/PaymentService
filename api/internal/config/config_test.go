package config

import "testing"

// run-renewals cobra antes da hora: só pode ligar com um pedido explícito.
func TestRunRenewalsIsOffByDefault(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true} {
		t.Setenv("RUN_RENEWALS_ENABLED", value)
		if cfg, err := Load(); err != nil || cfg.RunRenewals != want {
			t.Errorf("%q = %v, %v, esperava %v", value, cfg.RunRenewals, err, want)
		}
	}
	t.Setenv("RUN_RENEWALS_ENABLED", "sim")
	if _, err := Load(); err == nil {
		t.Error("um valor desconhecido precisa impedir a subida")
	}
}
