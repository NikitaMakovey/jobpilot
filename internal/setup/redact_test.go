package setup

import (
	"bytes"
	"strings"
	"testing"
)

func TestLooksSecret(t *testing.T) {
	cases := map[string]bool{
		"123456789:AAEtesttokentesttokentesttoken_xyz": true,
		"sk-ant-api03-TESTKEYTESTKEY":                  true,
		"0123456789abcdef0123456789abcdef0123":         true,
		"123456789":                                    false,
		"Europe/Lisbon":                                false,
		"https://jobs.example.com":                     false,
		"claude-sonnet-5-5":                            false,
		"90":                                           false,
	}
	for in, want := range cases {
		if got := LooksSecret(in); got != want {
			t.Errorf("LooksSecret(%q) = %v, want %v", in, got, want)
		}
	}
}

// A bot token typed into a non-secret field must never be printed in full.
func TestPrintItemsMasksSecretShapedValues(t *testing.T) {
	tok := "123456789:AAEtesttokentesttokentesttoken_xyz"
	var buf bytes.Buffer
	PrintItems(&buf, []Item{{Name: "TELEGRAM_CHAT_ID", Value: tok, Status: StatusFail, Note: "должен быть числом"}})
	if strings.Contains(buf.String(), tok) || strings.Contains(buf.String(), tok[:20]) {
		t.Fatalf("token leaked: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "_xyz") {
		t.Fatalf("expected masked tail in %q", buf.String())
	}
	if got := Display("USER_TIMEZONE", tok); strings.Contains(got, tok[:20]) {
		t.Fatalf("Display leaked: %q", got)
	}
}
