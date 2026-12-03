package guard

import "testing"

func TestDefaultAndOverride(t *testing.T) {
	l, err := ParseLimits("25", "big:100, free:0")
	if err != nil {
		t.Fatal(err)
	}
	if got := l.DailyBudget("anyone"); got != 25_000_000 {
		t.Errorf("default = %d", got)
	}
	if got := l.DailyBudget("big"); got != 100_000_000 {
		t.Errorf("override = %d", got)
	}
	// An explicit 0 means unlimited for that project, even with a default set.
	if got := l.DailyBudget("free"); got != 0 {
		t.Errorf("explicit zero = %d, want 0", got)
	}
}

func TestEmptyMeansUnlimited(t *testing.T) {
	l, err := ParseLimits("", "")
	if err != nil {
		t.Fatal(err)
	}
	if l.DailyBudget("x") != 0 {
		t.Fatal("no config should mean no cap")
	}
}

func TestFractionalDollars(t *testing.T) {
	l, _ := ParseLimits("0.5", "")
	if got := l.DailyBudget("x"); got != 500_000 {
		t.Fatalf("0.5 USD = %d micros, want 500000", got)
	}
}

func TestBadInputRejected(t *testing.T) {
	cases := [][2]string{
		{"abc", ""}, {"-5", ""}, {"NaN", ""}, {"Inf", ""}, {"9999999", ""},
		{"", "nocolon"}, {"", ":5"}, {"", "p:abc"}, {"", "p:-1"},
	}
	for _, c := range cases {
		if _, err := ParseLimits(c[0], c[1]); err == nil {
			t.Errorf("ParseLimits(%q, %q) should fail", c[0], c[1])
		}
	}
}
