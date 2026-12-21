package upstate

import (
	"strings"
	"testing"
	"unicode/utf8"
)

var (
	testEmail  = "bob" + "@" + "example.com"
	testStripe = "sk_" + "live_51Hxyzabcdefghij"
	testGithub = "ghp_" + "abcdefghijklmnopqrstuvwxyz0123"
)

func TestScrubMasksSecrets(t *testing.T) {
	s := newScrubber(nil)
	cases := []struct{ input, secret string }{
		{"password=hunter2 failed", "hunter2"},
		{`params: map[password:s3cr3t-pw user:bob]`, "s3cr3t-pw"},
		{`{"api_key":"abcd-1234-zzzz"}`, "abcd-1234-zzzz"},
		{"token: abc.def failed", "abc.def"},
		{"Authorization: Bearer abc123DEF456ghi789", "abc123DEF456ghi789"},
		{"connect postgres://app:p4ssw0rd" + "@" + "db.internal/app failed", "p4ssw0rd"},
		{"user " + testEmail + " not found", testEmail},
		{"card 4242 4242 4242 4242 declined", "4242 4242 4242 4242"},
		{"key " + testStripe + " leaked", testStripe},
		{"aws AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
		{"gh " + testGithub, testGithub},
		{"slack xoxb-123456789012-abcdefgh", "xoxb-123456789012-abcdefgh"},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.sig", "eyJzdWIiOiIxMjM0NTY3ODkwIn0"},
		{"hex 0123456789abcdef0123456789abcdef used", "0123456789abcdef0123456789abcdef"},
		{"b64 dGhpcyBpcyBhIHNlY3JldCB2YWx1ZQ== used", "dGhpcyBpcyBhIHNlY3JldCB2YWx1ZQ"},
		{"Key (api_key)=(topsecretvalue) already exists", "topsecretvalue"},
		{"cookie=_app_session_value", "_app_session_value"},
		{`{Password:hunter2 Name:bob}`, "hunter2"},
		{`config{Secret:map[value:hunter2] Other:1}`, "hunter2"},
		{`password:&{Value:hunter2 Extra:[a b]} tail`, "hunter2"},
		{`opts: token:map[a:[1 {deep x}]] done`, "deep"},
		{`"password": "a } b", "other": 1`, "a } b"},
		{"redis://:hunter2@myapp-redis:6379/0", "hunter2"},
		{"Key (api_key)=(ab)cd-secret) already exists.", "cd-secret"},
		{"Authorization: bearer abc123def", "abc123def"},
		{"authorization: BASIC dXNlcjpwdw==", "dXNlcjpwdw"},
		{"header token Ab3dEf9Gh", "Ab3dEf9Gh"},
	}
	for _, c := range cases {
		out := s.message(c.input)
		if strings.Contains(out, c.secret) {
			t.Errorf("leaked %q in %q", c.secret, out)
		}
		if !strings.Contains(out, filtered) {
			t.Errorf("nothing masked in %q -> %q", c.input, out)
		}
	}
}

func TestScrubWholeValuesWithSpacesInPlainAndEscapedJSON(t *testing.T) {
	s := newScrubber(nil)
	for _, in := range []string{
		`{"password":"alpha beta gamma"} tail`,
		`{"password":"alpha \"beta gamma\" delta"} tail`,
		`{\"password\":\"alpha beta gamma\"} tail`,
		`{\"user\":\"bob\",\"secret\":\"alpha \\\"beta\\\" gamma\"} tail`,
		`{\\\"password\\\":\\\"alpha beta gamma\\\"} tail`,
	} {
		out := s.message(in)
		for _, leaked := range []string{"alpha", "beta", "gamma"} {
			if strings.Contains(out, leaked) {
				t.Errorf("leaked %q in %q (from %q)", leaked, out, in)
			}
		}
	}
	if out := s.message(`{"password":"alpha beta"} tail`); !strings.HasSuffix(out, "tail") {
		t.Errorf("the rest of the message stays: %q", out)
	}
}

func TestScrubUnbalancedContainerMasksToTheEnd(t *testing.T) {
	out := newScrubber(nil).message(`password:map[a:b c:d and more`)
	if strings.Contains(out, "c:d") {
		t.Errorf("out = %q", out)
	}
}

func TestScrubKeepsOrdinaryMessagesReadable(t *testing.T) {
	s := newScrubber(nil)
	for _, in := range []string{
		"dial tcp 10.0.0.5:5432: connect: connection refused",
		"open /var/lib/postgresql/data: no such file or directory",
		"invalid memory address or nil pointer dereference",
		"post 7 not found",
		"ReallyLongCamelCaseIdentifierName failed",
		"a_long_snake_case_identifier_name_here",
		"passing the token to the next step",
	} {
		if out := s.message(in); out != in {
			t.Errorf("changed %q -> %q", in, out)
		}
	}
}

func TestScrubHonoursFilterKeys(t *testing.T) {
	out := newScrubber([]string{"Invoice_Ref"}).message("charge failed invoice_ref=INV-1 for acme")
	if strings.Contains(out, "INV-1") || !strings.Contains(out, "acme") {
		t.Errorf("out = %q", out)
	}
}

func TestScrubCutsAtAKilobyteWithoutSplittingACharacterAndDropsControlCharacters(t *testing.T) {
	out := newScrubber(nil).message(strings.Repeat("é", 2000) + "\x00\x07")
	if len(out) > 1024 || !utf8.ValidString(out) || strings.ContainsAny(out, "\x00\x07") {
		t.Errorf("len=%d valid=%v", len(out), utf8.ValidString(out))
	}
	if out := newScrubber(nil).message("a\tb\nc\x1bd\xff"); out != "a\tb\ncd" {
		t.Errorf("out = %q", out)
	}
}

func TestScrubNeverRaises(t *testing.T) {
	s := newScrubber(nil)
	for _, in := range []string{"", "\\", `password=`, `password:"`, `password:\"`, `password:\\\"`, "password:{", "(password)=(", strings.Repeat(`\`, 50)} {
		_ = s.message(in)
	}
}
