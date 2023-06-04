package console

import "testing"

func TestAuthenticator(t *testing.T) {
	seed := []byte("12345678901234567890")
	if Code(seed, 1) != "287082" {
		t.Fatal("RFC 6238 vector")
	}
	step, ok := Verify(seed, "287082", 2, -1)
	if !ok || step != 1 {
		t.Fatal("clock drift")
	}
	if _, ok = Verify(seed, "287082", 2, step); ok {
		t.Fatal("replayed step")
	}
	if _, ok = Verify(seed, "287082", 3, -1); ok {
		t.Fatal("expired step")
	}
	if AcceptPassword("password123456789", "someone") || AcceptPassword("short", "someone") {
		t.Fatal("accepted weak password")
	}
}

func TestPasswordPatterns(t *testing.T) {
	for _, s := range []string{"                  ", "aaaaaaaaaaaaaaaa", "abcdeabcdeabcde", "          short"} {
		if AcceptPassword(s, "amir") {
			t.Error("accepted weak pattern")
		}
	}
	if !AcceptPassword("a unique meadow in spring", "amir") {
		t.Error("rejected passphrase")
	}
}
