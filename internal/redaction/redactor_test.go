package redaction

import (
	"regexp"
	"strings"
	"testing"
)

// Measured feedback #10: [REDACTED_PHONE] hit 716 unix timestamps; CC hit
// hashes with no Luhn check; every IP hit was loopback. These tables come
// from the field data.
func TestPhoneRequiresFormatContext(t *testing.T) {
	r := NewPatternRedactor()
	redacted := []string{
		"call me at 555-867-5309",
		"call (415) 555-2671 today",
		"+1 415.555.2671",
		"555-867-5309 is my number", // start-of-text case
	}
	untouched := []string{
		`"created": 1753305600`,       // unix timestamp — the 716x false positive
		"id 1753305600123",            // bare digit run
		"n_params 7241000000",         // model metadata
		"9415-555-2671 order ref",     // digit run bleeding into phone-shaped tail
		"tracking 12345-415-555-2671", // longer digit run with phone-shaped tail
	}
	for _, s := range redacted {
		if out := r.Redact(s); !strings.Contains(out, "[REDACTED_PHONE]") {
			t.Errorf("real phone not redacted: %q -> %q", s, out)
		}
	}
	for _, s := range untouched {
		if out := r.Redact(s); out != s {
			t.Errorf("false positive: %q -> %q", s, out)
		}
	}
}

func TestCreditCardRequiresLuhn(t *testing.T) {
	r := NewPatternRedactor()
	// 4532015112830366 passes Luhn (Visa test number); 4532015112830367 fails.
	if out := r.Redact("card 4532015112830366 exp 12/28"); !strings.Contains(out, "[REDACTED_CC]") {
		t.Errorf("Luhn-valid CC not redacted: %q", out)
	}
	if out := r.Redact("hash 4532015112830367 in metadata"); strings.Contains(out, "[REDACTED_CC]") {
		t.Errorf("non-Luhn digit run redacted: %q", out)
	}
	// Separated form still validates.
	if out := r.Redact("4532 0151 1283 0366"); !strings.Contains(out, "[REDACTED_CC]") {
		t.Errorf("separated Luhn-valid CC not redacted: %q", out)
	}
}

func TestPrivateIPsSkippedByDefault(t *testing.T) {
	r := NewPatternRedactor()
	untouched := []string{
		"--host 127.0.0.1 --port 8001", // 100% of the measured IP hits
		"gateway 172.17.0.1",
		"lan 192.168.1.5",
		"internal 10.0.0.7",
	}
	for _, s := range untouched {
		if out := r.Redact(s); out != s {
			t.Errorf("private/loopback IP redacted by default: %q -> %q", s, out)
		}
	}
	if out := r.Redact("connect to 203.0.113.9 now"); !strings.Contains(out, "[REDACTED_IP]") {
		t.Errorf("public IP not redacted: %q", out)
	}
}

func TestPrivateIPsRedactedWhenOptedIn(t *testing.T) {
	r := NewPatternRedactorWithOptions(Options{RedactPrivateIPs: true})
	if out := r.Redact("--host 127.0.0.1"); !strings.Contains(out, "[REDACTED_IP]") {
		t.Errorf("opt-in private IP redaction not applied: %q", out)
	}
}

// The secret patterns were CORRECT in the field data — pin them.
func TestSecretPatternsStillWork(t *testing.T) {
	r := NewPatternRedactor()
	cases := map[string]string{
		"Authorization: Bearer abcdefghijklmnopqrstuvwxyz1234": "[REDACTED",
		"key sk-abcdefghijklmnopqrstuvwx":                      "[REDACTED",
		`"password": "hunter2secret"`:                          "[REDACTED",
		"ssn 123-45-6789":                                      "[REDACTED",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc":             "[REDACTED_JWT]",
		"AKIAIOSFODNN7EXAMPLE":                                 "[REDACTED_AWS_KEY]",
	}
	for in, want := range cases {
		if out := r.Redact(in); !strings.Contains(out, want) {
			t.Errorf("secret/PII no longer redacted: %q -> %q", in, out)
		}
	}
}

func TestLuhnValid(t *testing.T) {
	if !luhnValid("4532015112830366") {
		t.Error("valid Luhn rejected")
	}
	if luhnValid("4532015112830367") {
		t.Error("invalid Luhn accepted")
	}
	if luhnValid("12") {
		t.Error("too-short accepted")
	}
}

// NewFromConfig (the constructor cmd/elida/main.go's initRedactor uses)
// threads Config.RedactPrivateIPs through to the pattern set, same as
// NewPatternRedactorWithOptions.
func TestNewFromConfigThreadsRedactPrivateIPs(t *testing.T) {
	rDefault, err := NewFromConfig(Config{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if out := rDefault.Redact("--host 127.0.0.1"); out != "--host 127.0.0.1" {
		t.Errorf("default Config should skip private IPs: %q", out)
	}

	rOptIn, err := NewFromConfig(Config{Enabled: true, RedactPrivateIPs: true})
	if err != nil {
		t.Fatal(err)
	}
	if out := rOptIn.Redact("--host 127.0.0.1"); !strings.Contains(out, "[REDACTED_IP]") {
		t.Errorf("RedactPrivateIPs: true should redact private IPs: %q", out)
	}

	// Enabled flag and custom patterns still respected.
	if rDefault.IsEnabled() != true {
		t.Error("Enabled: true should produce an enabled redactor")
	}
	rDisabled, err := NewFromConfig(Config{Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if rDisabled.IsEnabled() {
		t.Error("Enabled: false should produce a disabled redactor")
	}
}

func TestRedactStoredHonorsValidation(t *testing.T) {
	r := NewPatternRedactor()
	const local = "private 127.0.0.1"
	if r.RedactStored(local) != local {
		t.Error("private IP unexpectedly hidden")
	}
	const mixed = local + " public 203.0.113.42"
	if r.RedactStored(mixed) != "[REDACTED]" {
		t.Error("a later matching IP was missed")
	}
	r.SetEnabled(false)
	for _, disabled := range []Redactor{r, &NoopRedactor{}} {
		if disabled.IsEnabled() || disabled.RedactStored(mixed) != mixed {
			t.Error("disabled policy changed history")
		}
	}
}

func TestRedactStoredPasswordMasks(t *testing.T) {
	r := NewPatternRedactor()
	for _, field := range []string{"password=example", "PWD: example", "{\"passwd\": \"example\"}"} {
		text := "keep this line\n" + field + "\nkeep that line"
		stored := r.Redact(text)
		if !strings.Contains(stored, "[REDACTED_PASSWORD]") || r.RedactStored(stored) != stored {
			t.Errorf("lost safe context for %s", field)
		}
		if r.RedactStored(text) != "[REDACTED]" || r.RedactStored(stored+"\n"+field) != "[REDACTED]" {
			t.Errorf("missed an unmasked value for %s", field)
		}
	}
	if r.RedactStored("password:secret=[REDACTED_PASSWORD]") != "[REDACTED]" {
		t.Error("suffix alone is not a masked password")
	}
}

func TestRedactStoredStopsAtFirstValidatedMatch(t *testing.T) {
	// A valid first candidate should cost the same regardless of how many follow.
	r := NewPatternRedactorWithPatterns([]Pattern{{
		Regex:    regexp.MustCompile("[0-9]+"),
		Validate: func(s string) bool { return s == "1" },
	}})
	measure := func(s string) float64 {
		return testing.AllocsPerRun(5, func() {
			if r.RedactStored(s) != "[REDACTED]" {
				t.Fatal("missed the first candidate")
			}
		})
	}
	small := measure("1 ")
	if large := measure("1 " + strings.Repeat("2 ", 4096)); large > small+10 {
		t.Errorf("allocations for an early match grew from %.0f to %.0f", small, large)
	}
}

func TestRedactStoredRejectedEmptyMatch(t *testing.T) {
	r := NewPatternRedactorWithPatterns([]Pattern{{
		Regex:    regexp.MustCompile("[0-9]*"),
		Validate: func(s string) bool { return s == "42" },
	}})
	if r.RedactStored("π42") != "[REDACTED]" || r.RedactStored("π") != "π" {
		t.Fatal("rejected empty match obscured a later value or the end of the field")
	}
}
