package modelcatalog

import "testing"

func TestAntigravityProviderName(t *testing.T) {
	if got := ProviderName("antigravity"); got != "Antigravity CLI" {
		t.Fatalf("ProviderName(antigravity) = %q", got)
	}
}
