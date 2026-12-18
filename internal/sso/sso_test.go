package sso

import "testing"

func TestNewRefusesIncompleteOrUnsafeSettings(t *testing.T) {
	ok := Config{Issuer: "https://id.example.com", ClientID: "c", ClientSecret: "s", RedirectURL: "https://watch.example.com/auth/sso/callback"}
	cases := map[string]func(*Config){
		"no client secret":     func(c *Config) { c.ClientSecret = "" },
		"no client id":         func(c *Config) { c.ClientID = "" },
		"plain http issuer":    func(c *Config) { c.Issuer = "http://id.example.com" },
		"issuer without host":  func(c *Config) { c.Issuer = "https://" },
		"unknown silent value": func(c *Config) { c.Silent = "sometimes" },
	}
	for name, mutate := range cases {
		c := ok
		mutate(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c, err := New(ok)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name() != "id.example.com" || !c.TrySilent(true) || c.TrySilent(false) {
		t.Fatalf("defaults: name %q, silent %v/%v", c.Name(), c.TrySilent(true), c.TrySilent(false))
	}
	local := ok
	local.Issuer = "http://127.0.0.1:9000"
	if _, err := New(local); err != nil {
		t.Fatalf("a loopback issuer for tests: %v", err)
	}
}

func TestSecondFactorByACRWhenSetElseAMR(t *testing.T) {
	c := &Client{}
	if !c.secondFactor("", []string{"hwk", "mfa"}) || c.secondFactor("2fa", []string{"pwd"}) {
		t.Fatal("without acr values, amr mfa decides")
	}
	c.cfg.SecondFactorACR = []string{"2fa"}
	if c.secondFactor("1fa", []string{"mfa"}) || !c.secondFactor("2fa", nil) {
		t.Fatal("with acr values, acr decides")
	}
}
