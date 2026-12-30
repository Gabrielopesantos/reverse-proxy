package config

import "testing"

func TestTrustedProxyCIDRs(t *testing.T) {
	env := []string{"RP_TRUSTED_PROXY_CIDRS=10.0.0.0/8, 192.0.2.1"}
	cfg, err := LoadBootstrap(nil, env)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.TrustedProxyCIDRs; len(got) != 2 || got[0].String() != "10.0.0.0/8" || got[1].String() != "192.0.2.1/32" {
		t.Errorf("from env: %v", got)
	}
	cfg, err = LoadBootstrap([]string{"-trusted-proxy-cidrs", "::1"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.TrustedProxyCIDRs; len(got) != 1 || got[0].String() != "::1/128" {
		t.Errorf("flag must win: %v", got)
	}
	if _, err := LoadBootstrap([]string{"-trusted-proxy-cidrs", "bad"}, nil); err == nil {
		t.Error("invalid value accepted")
	}
}
