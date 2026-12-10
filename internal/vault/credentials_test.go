package vault

import "testing"

func TestRedactor(t *testing.T) {
	r := NewRedactor([]string{"short", "abcdefgh", "abcdefgh-longer-secret"})
	if got := r.Apply("x abcdefgh-longer-secret y abcdefgh z short"); got != "x [secret removed] y [secret removed] z short" {
		t.Fatalf("apply = %q", got)
	}
	if got := secretStrings(`{"openai-codex":{"access":"eyJhbGciOiJSUzI1NiJ9.payload.sig","type":"oauth","expires":123}}`); len(got) != 1 {
		t.Fatalf("secretStrings = %q", got)
	}
}
