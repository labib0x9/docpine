package config

import (
	"strings"
	"testing"
)

func TestValidateCookieSecret(t *testing.T) {
	cases := map[string]bool{
		"":                       false,
		"docpine-dev-secret":     false,
		"short":                  false,
		strings.Repeat("a", 31):  false,
		strings.Repeat("a", 32):  true,
		strings.Repeat("ab", 32): true,
	}
	for secret, ok := range cases {
		if err := ValidateCookieSecret([]byte(secret)); (err == nil) != ok {
			t.Errorf("ValidateCookieSecret(%q) err = %v; want ok=%v", secret, err, ok)
		}
	}
}

func TestValidateAPIRejectsWildcardOrigin(t *testing.T) {
	cfg := &Config{
		OAuthGithub:    &OAuthGithub{SessionSecret: []byte(strings.Repeat("s", 32))},
		AllowedOrigins: []string{"https://ok.example", "*"},
	}
	if err := cfg.ValidateAPI(); err == nil {
		t.Fatal("wildcard origin must be rejected")
	}
	cfg.AllowedOrigins = []string{"https://ok.example"}
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
}

func TestIsTurnstileTestSecret(t *testing.T) {
	for secret, want := range map[string]bool{
		"":                                    true,
		"1x0000000000000000000000000000000AA": true,
		"2x0000000000000000000000000000000AA": true,
		"0x4AAAAAAAreal-secret":               false,
	} {
		if got := IsTurnstileTestSecret(secret); got != want {
			t.Errorf("IsTurnstileTestSecret(%q) = %v; want %v", secret, got, want)
		}
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" a, ,b ,")
	if strings.Join(got, "|") != "a|b" {
		t.Fatalf("splitList = %v", got)
	}
}
