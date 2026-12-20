package env_test

import (
	"slices"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/env"
)

// TestOrReadsTheVariable is the ordinary path: a set variable wins over the default.
func TestOrReadsTheVariable(t *testing.T) {
	t.Setenv("CLOUD_TEST_BRAND", "hanzo")
	if got := env.Or("CLOUD_TEST_BRAND", "zoo"); got != "hanzo" {
		t.Errorf("Or = %q, want hanzo", got)
	}
}

// TestOrFallsBackWhenUnset: an absent variable is the default, not "".
func TestOrFallsBackWhenUnset(t *testing.T) {
	if got := env.Or("CLOUD_TEST_ABSENT_a1b2", "zoo"); got != "zoo" {
		t.Errorf("Or = %q, want zoo", got)
	}
}

// TestABlankVariableIsNotAValue is the whole reason this is one function.
//
// Ten of the twenty-five readers this replaces took the raw string, so a variable
// holding spaces WON against the default and travelled on as a brand, a chain and
// a model name. An operator who sets a variable to whitespace has not set it.
func TestABlankVariableIsNotAValue(t *testing.T) {
	for _, blank := range []string{" ", "   ", "\t", "\n", " \t\n "} {
		t.Setenv("CLOUD_TEST_BLANK", blank)
		if got := env.Or("CLOUD_TEST_BLANK", "hanzo"); got != "hanzo" {
			t.Errorf("Or with %q = %q, want the default hanzo", blank, got)
		}
	}
}

// TestThePaddingIsNotPartOfTheValue: a padded value is used, without its padding.
func TestThePaddingIsNotPartOfTheValue(t *testing.T) {
	t.Setenv("CLOUD_TEST_PADDED", "  hanzo\n")
	if got := env.Or("CLOUD_TEST_PADDED", "zoo"); got != "hanzo" {
		t.Errorf("Or = %q, want hanzo", got)
	}
}

func TestTypedEnvHelpers(t *testing.T) {
	t.Setenv("CLOUD_TEST_FIRST_A", "   ")
	t.Setenv("CLOUD_TEST_FIRST_B", " hit ")
	if got := env.First("CLOUD_TEST_FIRST_A", "CLOUD_TEST_FIRST_B"); got != "hit" {
		t.Fatalf("First = %q, want hit", got)
	}
	if got := env.First("CLOUD_TEST_ABSENT_1", "CLOUD_TEST_ABSENT_2"); got != "" {
		t.Fatalf("First absent = %q, want empty", got)
	}

	t.Setenv("CLOUD_TEST_INT64", "42")
	if got := env.Int64("CLOUD_TEST_INT64", 7); got != 42 {
		t.Fatalf("Int64 = %d, want 42", got)
	}
	t.Setenv("CLOUD_TEST_INT64", "-5")
	if got := env.Int64("CLOUD_TEST_INT64", 7); got != 7 {
		t.Fatalf("Int64 negative = %d, want 7", got)
	}

	t.Setenv("CLOUD_TEST_FLOAT", "0.25")
	if got := env.Float("CLOUD_TEST_FLOAT", 0.5); got != 0.25 {
		t.Fatalf("Float = %v, want 0.25", got)
	}

	t.Setenv("CLOUD_TEST_BOOL", "yes")
	if !env.Bool("CLOUD_TEST_BOOL", false) {
		t.Fatal("Bool(yes) = false, want true")
	}
	t.Setenv("CLOUD_TEST_BOOL", "off")
	if env.Bool("CLOUD_TEST_BOOL", true) {
		t.Fatal("Bool(off) = true, want false")
	}
	t.Setenv("CLOUD_TEST_BOOL", "maybe")
	if !env.Bool("CLOUD_TEST_BOOL", true) {
		t.Fatal("Bool(maybe) should fall back to default")
	}

	t.Setenv("CLOUD_TEST_DUR", "250ms")
	if got := env.Duration("CLOUD_TEST_DUR", time.Second); got != 250*time.Millisecond {
		t.Fatalf("Duration = %v, want 250ms", got)
	}
	t.Setenv("CLOUD_TEST_DUR", "-1s")
	if got := env.Duration("CLOUD_TEST_DUR", time.Second); got != time.Second {
		t.Fatalf("Duration negative = %v, want 1s", got)
	}

	t.Setenv("CLOUD_TEST_LIST", " a, , b , c ")
	if got := env.List("CLOUD_TEST_LIST"); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("List = %v, want [a b c]", got)
	}
}
